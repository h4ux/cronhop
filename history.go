package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const keepLogs = 50 // per job

type Run struct {
	Job   string    `json:"job"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	OK    bool      `json:"ok"`
	Error string    `json:"error,omitempty"`
	Log   string    `json:"log"`
}

// runJob executes a job, saves its output to a log file and records the run.
// tee, if set, also gets the output.
func runJob(ctx context.Context, j *Job, tee io.Writer) Run {
	dir := filepath.Join(stateDir(), "logs", j.Name)
	r := Run{Job: j.Name, Start: time.Now()}
	r.Log = filepath.Join(dir, r.Start.Format("20060102-150405.000")+".log")

	err := os.MkdirAll(dir, 0o700)
	var f *os.File
	if err == nil {
		f, err = os.OpenFile(r.Log, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	}
	if err == nil {
		var w io.Writer = f
		if tee != nil {
			w = io.MultiWriter(f, tee)
		}
		err = execute(ctx, j, w)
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
	pruneLogs(dir)
	afterRun(j, r, prev, fails)
	return r
}

func appendRun(r Run) error {
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(stateDir(), "runs.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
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
	f, err := os.Open(filepath.Join(stateDir(), "runs.jsonl"))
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

func pruneLogs(dir string) {
	names, _ := filepath.Glob(filepath.Join(dir, "*.log"))
	sort.Strings(names) // timestamp names sort oldest first
	for len(names) > keepLogs {
		os.Remove(names[0])
		names = names[1:]
	}
}
