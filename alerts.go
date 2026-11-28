package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

// Paused jobs (from `cronhop pause` or auto-pause) live in a state file, so the user's config is never rewritten.
func pausedPath() string { return filepath.Join(stateDir(), "paused.json") }

// readPaused returns job name -> reason.
func readPaused() map[string]string {
	m := map[string]string{}
	if b, err := os.ReadFile(pausedPath()); err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

// shortcut: read-modify-write without a lock; a pause from the CLI racing an auto-pause can lose one. Add flock if it matters.
func setPaused(name, reason string, on bool) error {
	m := readPaused()
	if on {
		m[name] = reason
	} else {
		delete(m, name)
	}
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	tmp := pausedPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, pausedPath())
}

// resumeJob clears both kinds of pause: the state file and paused = true in the config (from imports).
func resumeJob(path string, j *Job) error {
	if err := setPaused(j.Name, "", false); err != nil {
		return err
	}
	if !j.Paused {
		return nil
	}
	return updateConfig(path, func(_ *globals, jobs []*Job) ([]*Job, error) {
		for _, x := range jobs {
			if x.Name == j.Name {
				x.Paused = false
			}
		}
		return jobs, nil
	})
}

// failStreak returns the job's latest recorded run and how many of its latest runs failed in a row.
func failStreak(runs []Run, job string) (last *Run, fails int) {
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].Job != job {
			continue
		}
		if last == nil {
			last = &runs[i]
		}
		if runs[i].OK {
			break
		}
		fails++
	}
	return last, fails
}

// afterRun sends alerts when a job starts failing or recovers, and auto-pauses it after too many failures.
func afterRun(j *Job, r Run, prev *Run, fails int) {
	switch {
	case !r.OK && (prev == nil || prev.OK):
		alert(j, "failed", r)
	case r.OK && prev != nil && !prev.OK:
		alert(j, "recovered", r)
	}
	if !r.OK && j.PauseAfter > 0 && fails+1 >= j.PauseAfter && readPaused()[j.Name] == "" {
		reason := fmt.Sprintf("auto: %d failures in a row", fails+1)
		if err := setPaused(j.Name, reason, true); err != nil {
			log.Printf("auto-pause %s: %v", j.Name, err)
			return
		}
		alert(j, "paused ("+reason+")", r)
	}
}

func alert(j *Job, status string, r Run) {
	msg := fmt.Sprintf("%s %s", j.Name, status)
	if !r.OK && r.Error != "" {
		msg += ": " + r.Error
	}
	desktopNotify(msg)
	if j.Notify == "" {
		return
	}
	// "text" suits Slack and Telegram (?chat_id= in the URL), "content" suits Discord; the rest is for custom hooks.
	body, _ := json.Marshal(map[string]string{"text": "cronhop: " + msg, "content": "cronhop: " + msg,
		"job": j.Name, "status": status, "error": r.Error})
	if err := postJSON(j.Notify, body); err != nil {
		log.Printf("notify %s: %v", j.Name, err)
	}
}

func postJSON(url string, body []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "cronhop")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		return errors.New(resp.Status)
	}
	return nil
}

// desktopNotify is best effort: there's no notifier on a headless server, and that's fine.
var desktopNotify = func(msg string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin": // message passed as an argument, never spliced into the script
		cmd = exec.Command("osascript", "-e", "on run argv", "-e",
			`display notification (item 1 of argv) with title "cronhop"`, "-e", "end run", msg)
	case "linux":
		if _, err := exec.LookPath("notify-send"); err != nil {
			return
		}
		cmd = exec.Command("notify-send", "cronhop", msg)
	default:
		return
	}
	cmd.Run()
}
