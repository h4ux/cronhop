package main

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/robfig/cron/v3"
)

const grace = time.Minute // a run later than this counts as missed (machine was asleep or off)

// due reports whether a job scheduled for next should run at now, and when it runs after that.
func due(next, now time.Time, onMissed string, s cron.Schedule) (bool, time.Time) {
	if now.Before(next) {
		return false, next
	}
	late := now.Sub(next) > grace
	return !(late && onMissed == "skip"), s.Next(now) // a missed backlog runs at most once
}

// active tracks jobs running in this process, so the scheduler, tray and web UI never overlap a job.
var active = struct {
	sync.Mutex
	m  map[string]bool
	wg sync.WaitGroup
}{m: map[string]bool{}}

// startRun runs j in the background. It returns false if j is already running.
func startRun(ctx context.Context, j *Job) bool {
	active.Lock()
	if active.m[j.Name] {
		active.Unlock()
		return false
	}
	active.m[j.Name] = true
	active.Unlock()
	active.wg.Add(1)
	go func() {
		defer active.wg.Done()
		r := runJob(ctx, j, nil)
		log.Printf("%s: ok=%v %s", j.Name, r.OK, r.Error)
		active.Lock()
		delete(active.m, j.Name)
		active.Unlock()
		if r.OK && !r.Skipped && ctx.Err() == nil {
			runAfter(ctx, j.Name)
		}
	}()
	return true
}

// runAfter starts the jobs set to run after name succeeds.
func runAfter(ctx context.Context, name string) {
	jobs, err := loadConfig(configPath())
	if err != nil {
		return
	}
	paused := readPaused()
	for _, j := range jobs {
		if j.Paused || paused[j.Name] != "" || !slices.Contains(j.After, name) {
			continue
		}
		log.Printf("%s: starting after %s", j.Name, name)
		if !startRun(ctx, j) {
			log.Printf("%s: still running, skipping the run after %s", j.Name, name)
		}
	}
}

func isRunning(name string) bool {
	active.Lock()
	defer active.Unlock()
	return active.m[name]
}

var errLocked = errors.New("another cronhop process is already scheduling jobs (service, tray or daemon)")

// lockScheduler makes sure only one process on this machine schedules jobs. The lock is released when the process exits.
func lockScheduler() error {
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(stateDir(), "scheduler.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return errLocked
	}
	return nil // f stays open on purpose: closing it would drop the lock
}

// schedule runs jobs on time until ctx is cancelled, reloading the config when the file changes.
func schedule(ctx context.Context, path string) error {
	jobs, err := loadConfig(path)
	if err != nil {
		log.Printf("config error, waiting for a fix: %v", err) // a service shouldn't crash-loop on a typo
	}
	mtime := modTime(path)
	log.Printf("cronhop: scheduling %d jobs from %s", len(jobs), path)
	next := map[string]time.Time{}
	var pruned time.Time

	for {
		now := time.Now().Round(0) // wall clock, so time spent asleep counts
		if m := modTime(path); !m.Equal(mtime) {
			mtime = m
			if nj, err := loadConfig(path); err != nil {
				log.Printf("config reload failed, keeping current jobs: %v", err)
			} else {
				jobs = nj
				log.Printf("config reloaded: %d jobs", len(jobs))
			}
		}

		if now.Sub(pruned) > time.Hour { // keep history within the limits set in Settings
			pruned = now
			if n, err := pruneHistory(historyLimits(path)); err != nil {
				log.Printf("history cleanup: %v", err)
			} else if n > 0 {
				log.Printf("history cleanup: removed %d old runs and logs", n)
			}
		}
		wake := now.Add(30 * time.Second) // poll cap: also how fast we notice wake-from-sleep, config edits and pauses
		paused := readPaused()
		for _, j := range jobs {
			if j.Paused || paused[j.Name] != "" {
				continue
			}
			key := j.Name + "\x00" + j.scheduleText() + "\x00" + j.Timezone
			n, ok := next[key]
			if !ok {
				n = j.sched.Next(now)
			}
			if n.IsZero() {
				continue // no run in the foreseeable future
			}
			fireAt := n
			run, n := due(n, now, j.OnMissed, j.sched)
			next[key] = n
			if !n.IsZero() && n.Before(wake) {
				wake = n
			}
			if !run {
				continue
			}
			jj := *j
			jj.Command = j.commandAt(fireAt) // a rule may bring its own command
			if !startRun(ctx, &jj) {
				log.Printf("%s: still running, skipping this run", j.Name)
			}
		}

		select {
		case <-ctx.Done():
			active.wg.Wait()
			return nil
		case <-time.After(time.Until(wake)):
		}
	}
}

// serve runs the scheduler (if no other process does) and the web UI (if addr is set) until ctx is cancelled.
// With mustSchedule, failing to get the scheduler lock is an error; otherwise it just means UI-only.
func serve(ctx context.Context, path, webAddr string, mustSchedule bool) error {
	errc := make(chan error, 2)
	n := 0
	if err := lockScheduler(); err == nil {
		n++
		go func() { errc <- schedule(ctx, path) }()
		go updateLoop(ctx, path)  // only the scheduling process checks, so there's one notification per machine
		go tailnetLoop(ctx, path) // and only it joins the tailnet: one device per machine
	} else if mustSchedule {
		return err
	} else {
		log.Printf("not scheduling here: %v", err)
	}
	if webAddr != "" {
		n++
		go func() { errc <- serveWeb(ctx, path, webAddr) }()
	}
	for ; n > 0; n-- {
		if err := <-errc; err != nil {
			return err
		}
	}
	<-ctx.Done()
	return nil
}

func modTime(path string) time.Time {
	fi, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}
