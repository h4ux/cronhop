package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// History limits, unless the config sets history_days / history_mb (0 = no limit).
const (
	defaultHistoryDays = 30
	defaultHistoryMB   = 200
)

// historyMu serializes writes to runs.jsonl within this process (appends vs. pruning rewrites).
// shortcut: another cronhop process appending during a prune can lose that one line; use flock if it matters.
var historyMu sync.Mutex

type Run struct {
	Job     string    `json:"job"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	OK      bool      `json:"ok"`
	Skipped bool      `json:"skipped,omitempty"` // the check's condition wasn't met, so the job didn't run
	Error   string    `json:"error,omitempty"`
	Log     string    `json:"log"`
}

// runFlow fills in secrets, runs the job's check step (if any) and then the job, with the check's values filled in.
func runFlow(ctx context.Context, j *Job, w io.Writer, r *Run) (err error) {
	j, used, err := j.withSecrets()
	w = redacting(w, used)
	defer func() { // the error is shown in history and alerts, so it mustn't carry a secret either
		if err != nil && len(used) > 0 {
			var b strings.Builder
			redacting(&b, used).Write([]byte(err.Error()))
			err = errors.New(b.String())
		}
	}()
	if err != nil {
		fmt.Fprintln(w, err)
		return err
	}
	if j.When != nil {
		res, err := runCheck(ctx, j)
		if err != nil {
			fmt.Fprintf(w, "check failed: %v\n", err)
			return err
		}
		fmt.Fprintf(w, "check: %s → %s\n", j.When.describe(), res.Why)
		if !res.Met {
			fmt.Fprintln(w, "condition not met, job skipped")
			r.Skipped = true
			return nil
		}
		for k, v := range res.Vars {
			fmt.Fprintf(w, "  {{%s}} = %s\n", k, truncate(v, 200))
		}
		fmt.Fprintln(w, "---")
		j = j.withVars(res.Vars)
	}
	delay := j.RetryDelay
	if delay <= 0 {
		delay = 30 * time.Second
	}
	for n := 1; ; n++ {
		err := runOnce(ctx, j, w)
		if err == nil || n > j.Retries || ctx.Err() != nil {
			return err
		}
		fmt.Fprintf(w, "\n--- attempt %d of %d failed (%v); trying again in %s\n", n, j.Retries+1, err, delay)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(delay):
		}
		delay = min(delay*2, time.Hour)
	}
}

// runOnce runs the job and applies its success check, if it has one.
func runOnce(ctx context.Context, j *Job, w io.Writer) error {
	if j.Expect == nil {
		return execute(ctx, j, w)
	}
	var out bytes.Buffer
	status, err := executeOut(ctx, j, w, &out)
	if err != nil {
		return err
	}
	res := &checkResult{Status: status, Vars: map[string]string{}}
	if err := j.Expect.w.evaluate(out.Bytes(), res); err != nil {
		return errors.New(strings.Replace(err.Error(), "check:", "success check:", 1))
	}
	fmt.Fprintf(w, "\nsuccess check: %s → %s\n", j.Expect.describe(), res.Why)
	if !res.Met {
		return fmt.Errorf("success check failed: %s", res.Why)
	}
	return nil
}

// runJob executes a job, saves its output to a log file and records the run.
// tee, if set, also gets the output.
func runJob(ctx context.Context, j *Job, tee io.Writer) Run {
	dir := filepath.Join(stateDir(), "logs", j.Name)
	r := Run{Job: j.Name, Start: time.Now()}
	base := filepath.Join(dir, r.Start.Format("20060102-150405.000"))
	r.Log = base + ".log"

	err := os.MkdirAll(dir, 0o700)
	var f *os.File
	for i := 2; err == nil; i++ {
		if f, err = os.OpenFile(r.Log, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); errors.Is(err, os.ErrExist) && i < 100 {
			r.Log, err = fmt.Sprintf("%s-%d.log", base, i), nil // two runs in the same millisecond
			continue
		}
		break
	}
	if err == nil {
		var w io.Writer = f
		if tee != nil {
			w = io.MultiWriter(f, tee)
		}
		err = runFlow(ctx, j, w, &r)
		f.Close()
	}
	r.End, r.OK = time.Now(), err == nil
	if err != nil {
		r.Error = err.Error()
	}
	runs, _ := readRuns() // before appending: the previous state decides failed/recovered alerts
	prev, fails := failStreak(runs, j.Name)
	if err := appendRun(r); err != nil {
		log.Printf("record run of %s: %v", j.Name, err)
	}
	afterRun(j, r, prev, fails)
	return r
}

func appendRun(r Run) error {
	historyMu.Lock()
	defer historyMu.Unlock()
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(runsPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	b, _ := json.Marshal(r)
	_, err = f.Write(append(b, '\n'))
	return err
}

// readRuns returns all recorded runs, oldest first.
// shortcut: reads the whole history file; add rotation once it gets large.
func readRuns() ([]Run, error) {
	f, err := os.Open(runsPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var runs []Run
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r Run
		if json.Unmarshal(sc.Bytes(), &r) == nil {
			runs = append(runs, r)
		}
	}
	return runs, sc.Err()
}

// lastRuns returns the most recent run of each job.
func lastRuns() (map[string]Run, error) {
	runs, err := readRuns()
	last := map[string]Run{}
	for _, r := range runs {
		last[r.Job] = r
	}
	return last, err
}

func runsPath() string { return filepath.Join(stateDir(), "runs.jsonl") }

func historyLimits(path string) (days, mb int) {
	g := readGlobals(path)
	days, mb = defaultHistoryDays, defaultHistoryMB
	if g.HistoryDays != nil {
		days = *g.HistoryDays
	}
	if g.HistoryMB != nil {
		mb = *g.HistoryMB
	}
	return days, mb
}

type logFile struct {
	path string
	size int64
	mod  time.Time
}

func listLogs() []logFile {
	var out []logFile
	filepath.WalkDir(filepath.Join(stateDir(), "logs"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".log") {
			if fi, err := d.Info(); err == nil {
				out = append(out, logFile{p, fi.Size(), fi.ModTime()})
			}
		}
		return nil
	})
	sort.Slice(out, func(i, k int) bool { return out[i].mod.Before(out[k].mod) })
	return out
}

type historyUsage struct {
	Bytes  int64     `json:"bytes"`
	Runs   int       `json:"runs"`
	Logs   int       `json:"logs"`
	Oldest time.Time `json:"oldest,omitzero"`
}

func historyStats() historyUsage {
	var u historyUsage
	for _, l := range listLogs() {
		u.Bytes += l.size
		u.Logs++
	}
	if fi, err := os.Stat(runsPath()); err == nil {
		u.Bytes += fi.Size()
	}
	runs, _ := readRuns()
	u.Runs = len(runs)
	if len(runs) > 0 {
		u.Oldest = runs[0].Start
	}
	return u
}

// pruneHistory drops runs and logs older than days, then the oldest logs (and, if still needed, the oldest
// runs) until history fits in mb. 0 means no limit.
func pruneHistory(days, mb int) (removed int, err error) {
	historyMu.Lock()
	defer historyMu.Unlock()
	logs := listLogs()
	var cutoff time.Time
	if days > 0 {
		cutoff = time.Now().AddDate(0, 0, -days)
	}
	keep := logs[:0]
	for _, l := range logs {
		if !cutoff.IsZero() && l.mod.Before(cutoff) {
			if os.Remove(l.path) == nil {
				removed++
			}
			continue
		}
		keep = append(keep, l)
	}
	logs = keep

	runs, err := readRuns()
	if err != nil {
		return removed, err
	}
	all := runs
	i := 0
	for i < len(runs) && !cutoff.IsZero() && runs[i].Start.Before(cutoff) {
		i++
	}
	runs = runs[i:]
	if mb > 0 {
		limit := int64(mb) << 20
		total := int64(0)
		for _, l := range logs {
			total += l.size
		}
		lines := make([]int64, len(runs))
		for k, r := range runs {
			b, _ := json.Marshal(r)
			lines[k] = int64(len(b) + 1)
			total += lines[k]
		}
		for len(logs) > 0 && total > limit { // logs are the bulk; they go first
			if os.Remove(logs[0].path) == nil {
				removed++
			}
			total -= logs[0].size
			logs = logs[1:]
		}
		for len(runs) > 0 && total > limit {
			total -= lines[0]
			runs, lines = runs[1:], lines[1:]
			i++
		}
	}
	if i == 0 {
		return removed, nil
	}
	for _, r := range all[:i] { // a dropped run's output goes too, whatever its file date
		if r.Log != "" && os.Remove(r.Log) == nil {
			removed++
		}
	}
	// rewrite runs.jsonl without the dropped runs, atomically
	var buf bytes.Buffer
	for _, r := range runs {
		b, _ := json.Marshal(r)
		buf.Write(append(b, '\n'))
	}
	tmp := runsPath() + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		return removed, err
	}
	return removed + i, os.Rename(tmp, runsPath())
}
