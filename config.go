package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/robfig/cron/v3"
)

type Job struct {
	Name     string        `toml:"name"`
	Schedule string        `toml:"schedule"`
	Target   string        `toml:"target"`    // "local", "ssh://user@host:port", or an http(s) URL
	Command  string        `toml:"command"`   // shell command; unused for http targets
	Timeout  time.Duration `toml:"timeout"`   // "30m"; 0 = no timeout
	OnMissed string        `toml:"on_missed"` // "run-once" (default) or "skip", for runs missed while asleep
	Paused   bool          `toml:"paused"`
	Timezone string        `toml:"timezone"` // IANA name, e.g. "Europe/Berlin"; default: system timezone

	// http targets only. Basic auth: put it in the URL, https://user:pass@host/path.
	Method  string            `toml:"method"` // default GET
	Headers map[string]string `toml:"headers"`
	Body    string            `toml:"body"`

	Notify     string `toml:"notify"`      // webhook URL for failure/recovery alerts; defaults to the top-level notify
	PauseAfter int    `toml:"pause_after"` // auto-pause after this many failures in a row; 0 = never

	Rules []*Rule `toml:"rule"` // smart schedules, in addition to (or instead of) schedule
	When  *When   `toml:"when"` // check step: run only if its condition holds

	Expect     *Expect       `toml:"expect"`      // success check on the job's own result
	Retries    int           `toml:"retries"`     // retry a failed run this many times
	RetryDelay time.Duration `toml:"retry_delay"` // before the first retry (default 30s), doubling each time
	After      []string      `toml:"after"`       // also run when one of these jobs succeeds

	sched     cron.Schedule
	notifyOwn string // notify as written for this job, before the top-level default; what gets saved
}

var (
	parser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
	nameRe = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*$`) // used as a directory name
)

func loadConfig(path string) ([]*Job, error) {
	var c struct {
		Notify       string   `toml:"notify"`
		CheckUpdates *bool    `toml:"check_updates"` // these are read by readGlobals; listed so they aren't unknown keys
		AutoUpdate   bool     `toml:"auto_update"`
		HistoryDays  *int     `toml:"history_days"`
		HistoryMB    *int     `toml:"history_mb"`
		StatusPage   bool     `toml:"status_page"`
		Fleet        string   `toml:"fleet"`
		FleetPort    int      `toml:"fleet_port"`
		Tailnet      bool     `toml:"tailnet"`      // v0.8: now fleet = "member"
		TailnetName  string   `toml:"tailnet_name"` // v0.8, no longer used
		TailnetAllow []string `toml:"tailnet_allow"`
		Job          []*Job   `toml:"job"`
	}
	md, err := toml.DecodeFile(path, &c)
	if err != nil {
		return nil, err
	}
	if u := md.Undecoded(); len(u) > 0 {
		return nil, fmt.Errorf("unknown config keys: %v", u)
	}
	seen := map[string]bool{}
	if c.Notify != "" && !isHTTP(c.Notify) {
		return nil, errors.New("notify must be an http(s) URL")
	}
	if c.Fleet != "" && c.Fleet != "controller" && c.Fleet != "member" {
		return nil, errors.New(`fleet must be "controller" or "member"`)
	}
	if c.FleetPort < 0 || c.FleetPort > 65535 {
		return nil, errors.New("fleet_port must be a port number, 1 to 65535")
	}
	for _, j := range c.Job {
		j.notifyOwn = j.Notify
		if j.Notify == "" {
			j.Notify = c.Notify
		}
		if err := j.validate(); err != nil {
			return nil, fmt.Errorf("job %q: %w", j.Name, err)
		}
		if seen[j.Name] {
			return nil, fmt.Errorf("job %q: duplicate name", j.Name)
		}
		seen[j.Name] = true
	}
	return c.Job, checkChains(c.Job)
}

// checkChains makes sure every "after" names a job and no chain loops back on itself.
func checkChains(jobs []*Job) error {
	byName := map[string]*Job{}
	for _, j := range jobs {
		byName[j.Name] = j
	}
	state := map[string]int{} // 1 = visiting, 2 = done
	var visit func(j *Job) error
	visit = func(j *Job) error {
		switch state[j.Name] {
		case 1:
			return fmt.Errorf("job %q: its \"after\" jobs loop back to it", j.Name)
		case 2:
			return nil
		}
		state[j.Name] = 1
		for _, a := range j.After {
			p, ok := byName[a]
			if !ok {
				return fmt.Errorf("job %q: runs after %q, but there's no such job", j.Name, a)
			}
			if err := visit(p); err != nil {
				return err
			}
		}
		state[j.Name] = 2
		return nil
	}
	for _, j := range jobs {
		if err := visit(j); err != nil {
			return err
		}
	}
	return nil
}

// Expect is a success check on the job's own result, e.g. the JSON field ok equals true.
type Expect struct {
	Path  string `toml:"path,omitempty" json:"path"` // as in a check: "" = whole output, "@status", or a JSON field
	Op    string `toml:"op" json:"op"`
	Value string `toml:"value,omitempty" json:"value"`

	w *When
}

func (e *Expect) validate(loc *time.Location) error {
	if e.Op == "" {
		return errors.New("success check: pick a condition")
	}
	w := &When{Target: "local", Command: "-", Path: e.Path, Op: e.Op, Value: e.Value}
	if err := w.validate(); err != nil {
		return errors.New(strings.Replace(err.Error(), "check:", "success check:", 1))
	}
	w.loc = loc
	e.w = w
	return nil
}

func (e *Expect) describe() string { return strings.TrimPrefix(e.w.describe(), "if ") }

func (j *Job) validate() error {
	if !nameRe.MatchString(j.Name) {
		return errors.New("name must use only letters, digits, '.', '_' or '-'")
	}
	loc := time.Local
	if j.Timezone != "" {
		var err error
		if loc, err = time.LoadLocation(j.Timezone); err != nil {
			return fmt.Errorf("timezone: %w", err)
		}
	}
	var ms multiSchedule
	if strings.TrimSpace(j.Schedule) != "" {
		spec := j.Schedule
		if j.Timezone != "" {
			if strings.Contains(spec, "TZ=") {
				return errors.New("set the timezone with either timezone or CRON_TZ=, not both")
			}
			spec = "CRON_TZ=" + j.Timezone + " " + spec
		}
		s, err := parser.Parse(spec)
		if err != nil {
			return fmt.Errorf("schedule: %w", err)
		}
		ms.cron = s
	} else if len(j.Rules) == 0 && len(j.After) == 0 {
		return errors.New("add a schedule, a rule, or a job to run after")
	}
	for i, r := range j.Rules {
		if err := r.parse(loc); err != nil {
			return fmt.Errorf("rule %d: %w", i+1, err)
		}
	}
	ms.rules = j.Rules
	j.sched = ms
	if j.When != nil {
		if err := j.When.validate(); err != nil {
			return err
		}
		j.When.loc = loc
	}
	if j.Expect != nil {
		if err := j.Expect.validate(loc); err != nil {
			return err
		}
	}
	if j.Retries < 0 || j.Retries > 10 {
		return errors.New("retries must be between 0 and 10")
	}
	if j.RetryDelay < 0 {
		return errors.New("retry_delay can't be negative")
	}
	for _, a := range j.After {
		if a == j.Name {
			return errors.New("a job can't run after itself")
		}
	}
	if j.Notify != "" && !isHTTP(j.Notify) {
		return errors.New("notify must be an http(s) URL")
	}
	if j.PauseAfter < 0 {
		return errors.New("pause_after must be 0 or more")
	}
	switch j.OnMissed {
	case "":
		j.OnMissed = "run-once"
	case "run-once", "skip":
	default:
		return errors.New(`on_missed must be "run-once" or "skip"`)
	}
	if j.Target == "" {
		j.Target = "local"
	}
	kind, err := j.kind()
	if err != nil {
		return err
	}
	if kind != "http" {
		// the job's command may be left empty only if every run comes from a rule with its own command
		needCmd := j.Schedule != "" || len(j.After) > 0
		for _, r := range j.Rules {
			needCmd = needCmd || r.Command == ""
		}
		if needCmd && strings.TrimSpace(j.Command) == "" {
			return errors.New("command is required")
		}
		if j.Method != "" || j.Headers != nil || j.Body != "" {
			return errors.New("method, headers and body only apply to http targets")
		}
	} else {
		for _, r := range j.Rules {
			if r.Command != "" {
				return errors.New("rules can't have their own command when the job calls a URL")
			}
		}
	}
	if kind != "http" {
		return nil // validating twice must work, so only http jobs get a default method
	}
	j.Method = strings.ToUpper(j.Method)
	if j.Method == "" {
		j.Method = "GET"
	}
	if !methodRe.MatchString(j.Method) {
		return fmt.Errorf("bad method %q", j.Method)
	}
	return nil
}

var methodRe = regexp.MustCompile(`^[A-Z]+$`)

func isHTTP(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// displayTarget hides any password in the target URL.
func (j *Job) displayTarget() string {
	if u, err := url.Parse(j.Target); err == nil && u.User != nil {
		return u.Redacted()
	}
	return j.Target
}

func (j *Job) kind() (string, error) {
	if j.Target == "local" {
		return "local", nil
	}
	u, err := url.Parse(j.Target)
	if err != nil {
		return "", fmt.Errorf("target: %w", err)
	}
	switch {
	case u.Scheme == "ssh" && u.Hostname() != "" && !strings.HasPrefix(u.Hostname(), "-"):
		return "ssh", nil
	case (u.Scheme == "http" || u.Scheme == "https") && u.Host != "":
		return "http", nil
	}
	return "", errors.New(`target must be "local", "ssh://[user@]host[:port]" or an http(s) URL`)
}

func xdgDir(env, fallback string) string {
	if d := os.Getenv(env); d != "" {
		return filepath.Join(d, "cronhop")
	}
	return filepath.Join(homeDir(), fallback, "cronhop")
}

// homeDir works even without $HOME (systemd system services don't set it).
func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		return u.HomeDir
	}
	return "/"
}

func configPath() string {
	if p := os.Getenv("CRONHOP_CONFIG"); p != "" {
		return p
	}
	return filepath.Join(xdgDir("XDG_CONFIG_HOME", ".config"), "jobs.toml")
}

func stateDir() string { return xdgDir("XDG_STATE_HOME", ".local/state") }

const exampleConfig = `# cronhop jobs. Schedules use cron syntax ("0 3 * * *") or @every 15m, @hourly, @daily.
# Targets: "local", "ssh://user@host[:port]" (uses your ssh config and agent), or an http(s) URL.

[[job]]
name     = "hello"
schedule = "@every 1h"
target   = "local"
command  = "echo hello from cronhop"

# [[job]]
# name      = "db-backup"
# schedule  = "0 3 * * *"
# target    = "ssh://deploy@prod-1"
# command   = "/opt/backup.sh"
# timeout   = "30m"
# on_missed = "run-once"   # or "skip"

# [[job]]
# name     = "ping-api"
# schedule = "@every 5m"
# target   = "https://example.com/health"
`
