package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
)

// jobInput is a job as the dashboard sends and receives it.
type jobInput struct {
	Name       string            `json:"name"`
	Schedule   string            `json:"schedule"`
	Timezone   string            `json:"timezone"`
	Target     string            `json:"target"`
	Command    string            `json:"command"`
	Method     string            `json:"method"`
	Headers    map[string]string `json:"headers"`
	Body       string            `json:"body"`
	Timeout    string            `json:"timeout"`
	OnMissed   string            `json:"on_missed"`
	Notify     string            `json:"notify"`
	PauseAfter int               `json:"pause_after"`
	Rules      []*Rule           `json:"rules"`
	When       *When             `json:"when"`
	Expect     *Expect           `json:"expect"`
	Retries    int               `json:"retries"`
	RetryDelay string            `json:"retry_delay"`
	After      []string          `json:"after"`
}

func (in jobInput) job() (*Job, error) {
	j := &Job{Name: strings.TrimSpace(in.Name), Schedule: strings.TrimSpace(in.Schedule), Timezone: strings.TrimSpace(in.Timezone),
		Target: strings.TrimSpace(in.Target), Command: in.Command, Method: in.Method, Body: in.Body,
		OnMissed: in.OnMissed, Notify: strings.TrimSpace(in.Notify), PauseAfter: in.PauseAfter, Rules: in.Rules, When: in.When,
		Expect: in.Expect, Retries: in.Retries}
	for _, a := range in.After {
		if a = strings.TrimSpace(a); a != "" {
			j.After = append(j.After, a)
		}
	}
	if t := strings.TrimSpace(in.RetryDelay); t != "" {
		d, err := time.ParseDuration(t)
		if err != nil || d < 0 {
			return nil, fmt.Errorf("retry delay: use a duration like 30s or 5m")
		}
		j.RetryDelay = d
	}
	if len(in.Headers) > 0 {
		j.Headers = in.Headers
	}
	if t := strings.TrimSpace(in.Timeout); t != "" {
		d, err := time.ParseDuration(t)
		if err != nil || d < 0 {
			return nil, fmt.Errorf("timeout: use a duration like 30s, 10m or 2h")
		}
		j.Timeout = d
	}
	j.notifyOwn = j.Notify
	if kind, _ := j.kind(); kind == "http" {
		j.Command = ""
	} else {
		j.Method, j.Headers, j.Body = "", nil, ""
	}
	return j, j.validate()
}

func inputOf(j *Job) jobInput {
	in := jobInput{Name: j.Name, Schedule: j.Schedule, Timezone: j.Timezone, Target: j.Target, Command: j.Command,
		Headers: j.Headers, Body: j.Body, OnMissed: j.OnMissed, Notify: j.notifyOwn, PauseAfter: j.PauseAfter, Rules: j.Rules, When: j.When,
		Expect: j.Expect, Retries: j.Retries, After: j.After}
	if j.RetryDelay > 0 {
		in.RetryDelay = fmtDuration(j.RetryDelay)
	}
	if kind, _ := j.kind(); kind == "http" {
		in.Method = j.Method
	}
	if j.Timeout > 0 {
		in.Timeout = fmtDuration(j.Timeout)
	}
	return in
}

// fmtDuration prints 30m instead of 30m0s.
func fmtDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// globals are the config's top-level settings.
type globals struct {
	Notify       string `toml:"notify,omitempty"`        // default alert webhook
	CheckUpdates *bool  `toml:"check_updates,omitempty"` // nil = on
	AutoUpdate   bool   `toml:"auto_update,omitempty"`   // install new releases by itself
	HistoryDays  *int   `toml:"history_days,omitempty"`  // keep runs this many days; nil = default, 0 = forever
	HistoryMB    *int   `toml:"history_mb,omitempty"`    // cap history at this size; nil = default, 0 = no cap

	StatusPage   bool     `toml:"status_page,omitempty"`   // serve /status and /badge/<job>.svg without a token
	Fleet        string   `toml:"fleet,omitempty"`         // "controller" manages the fleet; "member" is managed by it
	FleetPort    int      `toml:"fleet_port,omitempty"`    // the fleet's port on Tailscale; default 8786, the same on every machine
	Tailnet      bool     `toml:"tailnet,omitempty"`       // v0.8 for fleet = "member"
	TailnetAllow []string `toml:"tailnet_allow,omitempty"` // on Tailscale: other logins or tag:name let in, besides the owner
}

func readGlobals(path string) globals {
	var g globals
	toml.DecodeFile(path, &g)
	return g
}

func readGlobalNotify(path string) string { return readGlobals(path).Notify }

func (g globals) updatesOn() bool { return g.CheckUpdates == nil || *g.CheckUpdates }

var configMu sync.Mutex

// updateConfig loads the config, lets f change it, and saves it. It refuses to touch a config that doesn't parse,
// so a hand edit in progress is never overwritten.
func updateConfig(path string, f func(g *globals, jobs []*Job) ([]*Job, error)) error {
	configMu.Lock()
	defer configMu.Unlock()
	jobs, err := loadConfig(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("the config file has an error, fix it first (%s): %w", path, err)
	}
	g := readGlobals(path)
	if jobs, err = f(&g, jobs); err != nil {
		return err
	}
	if g.Notify != "" && !isHTTP(g.Notify) {
		return errors.New("the alert webhook must be an http(s) URL")
	}
	seen := map[string]bool{}
	for _, j := range jobs {
		if seen[j.Name] {
			return fmt.Errorf("there's already a job named %q", j.Name)
		}
		seen[j.Name] = true
	}
	return saveConfig(path, g, jobs)
}

// saveConfig writes the config atomically and keeps the previous version as jobs.toml.bak.
// Comments in the file aren't kept: the TOML is regenerated from the jobs.
func saveConfig(path string, g globals, jobs []*Job) error {
	b, err := encodeConfig(g, jobs, "# cronhop jobs. Edit here or in the dashboard (`cronhop open`).\n"+
		"# Saving from the dashboard rewrites this file without comments; the previous version is kept in jobs.toml.bak.\n\n")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if old, err := os.ReadFile(path); err == nil {
		if err := os.WriteFile(path+".bak", old, 0o600); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func encodeConfig(g globals, jobs []*Job, header string) ([]byte, error) {
	type fileJob struct {
		Name       string            `toml:"name"`
		Schedule   string            `toml:"schedule,omitempty"`
		Timezone   string            `toml:"timezone,omitempty"`
		Target     string            `toml:"target"`
		Command    string            `toml:"command,omitempty"`
		Method     string            `toml:"method,omitempty"`
		Headers    map[string]string `toml:"headers,omitempty"`
		Body       string            `toml:"body,omitempty"`
		Timeout    string            `toml:"timeout,omitempty"`
		OnMissed   string            `toml:"on_missed,omitempty"`
		Notify     string            `toml:"notify,omitempty"`
		PauseAfter int               `toml:"pause_after,omitzero"`
		Paused     bool              `toml:"paused,omitempty"`
		After      []string          `toml:"after,omitempty"`
		Retries    int               `toml:"retries,omitzero"`
		RetryDelay string            `toml:"retry_delay,omitempty"`
		Rule       []*Rule           `toml:"rule,omitempty"`
		When       *When             `toml:"when,omitempty"`
		Expect     *Expect           `toml:"expect,omitempty"`
	}
	var doc struct {
		globals
		Job []fileJob `toml:"job"`
	}
	doc.globals = g
	for _, j := range jobs {
		in := inputOf(j)
		if in.Method == "GET" {
			in.Method = ""
		}
		if in.OnMissed == "run-once" {
			in.OnMissed = ""
		}
		doc.Job = append(doc.Job, fileJob{in.Name, in.Schedule, in.Timezone, in.Target, in.Command, in.Method, in.Headers,
			in.Body, in.Timeout, in.OnMissed, in.Notify, in.PauseAfter, j.Paused, in.After, in.Retries, in.RetryDelay, in.Rules, in.When, in.Expect})
	}
	var buf bytes.Buffer
	buf.WriteString(header)
	err := toml.NewEncoder(&buf).Encode(doc)
	return buf.Bytes(), err
}
