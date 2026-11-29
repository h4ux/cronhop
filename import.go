package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// readSource returns crontab text from a file, "-" (stdin), an http(s) URL, or ssh://host (its `crontab -l`).
// untrusted is true when the text came from the network or a pipe, so imported jobs start paused.
func readSource(src string) (data []byte, untrusted bool, err error) {
	switch {
	case src == "-":
		data, err = io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		return data, true, err
	case strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://"):
		c := http.Client{Timeout: 30 * time.Second}
		resp, err := c.Get(src)
		if err != nil {
			return nil, true, err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			return nil, true, fmt.Errorf("fetch %s: %s", src, resp.Status)
		}
		data, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return data, true, err
	case strings.HasPrefix(src, "ssh://"):
		j := &Job{Target: src, Command: "crontab -l", Timeout: 30 * time.Second}
		if _, err := j.kind(); err != nil {
			return nil, false, err
		}
		var buf bytes.Buffer
		if err := execute(context.Background(), j, &buf); err != nil {
			return nil, false, fmt.Errorf("crontab -l on %s: %w: %s", src, err, strings.TrimSpace(buf.String()))
		}
		return buf.Bytes(), false, nil
	}
	data, err = os.ReadFile(src)
	return data, false, err
}

// parseCrontab turns user-crontab lines into jobs running on target. Lines it can't use become warnings.
func parseCrontab(data []byte, target string, taken map[string]bool) (jobs []*Job, warnings []string) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		warn := func(msg string) { warnings = append(warnings, fmt.Sprintf("line %d: %s: %s", n, msg, line)) }
		f := strings.Fields(line)
		var sched, cmd string
		switch {
		case f[0] == "@reboot":
			warn("@reboot is not supported, skipped")
			continue
		case strings.HasPrefix(f[0], "@"):
			sched, cmd = f[0], afterFields(line, 1)
		case strings.Contains(f[0], "="):
			warn("environment variable skipped (set it inside the command instead)")
			continue
		case len(f) >= 6:
			sched, cmd = strings.Join(f[:5], " "), afterFields(line, 5)
		default:
			warn("not a crontab entry, skipped")
			continue
		}
		if strings.Contains(cmd, "%") {
			warn(`contains "%", which cron treats as a newline; imported as-is`)
		}
		j := &Job{Name: jobName(cmd, taken), Schedule: sched, Target: target, Command: cmd}
		if err := j.validate(); err != nil {
			delete(taken, j.Name)
			warn(err.Error())
			continue
		}
		jobs = append(jobs, j)
	}
	return jobs, warnings
}

func afterFields(s string, n int) string {
	for i := 0; i < n; i++ {
		s = strings.TrimLeft(s, " \t")
		k := strings.IndexAny(s, " \t")
		if k < 0 {
			return ""
		}
		s = s[k:]
	}
	return strings.TrimSpace(s)
}

var badNameChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// jobName derives a unique name from the command's program, e.g. "/opt/backup.sh -v" -> "backup.sh".
func jobName(cmd string, taken map[string]bool) string {
	base := ""
	if f := strings.Fields(cmd); len(f) > 0 {
		base = strings.Trim(badNameChars.ReplaceAllString(filepath.Base(f[0]), "-"), ".-")
	}
	if base == "" {
		base = "job"
	}
	name := base
	for i := 2; taken[name]; i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	taken[name] = true
	return name
}

// parseImport reads either a cronhop jobs file (TOML with [[job]]) or crontab lines.
// Crontab jobs run on target; jobs from a cronhop file keep their own targets.
func parseImport(data []byte, target string, taken map[string]bool) (jobs []*Job, warnings []string) {
	var file struct {
		Notify       string   `toml:"notify"`
		CheckUpdates *bool    `toml:"check_updates"`
		AutoUpdate   bool     `toml:"auto_update"`
		HistoryDays  *int     `toml:"history_days"`
		HistoryMB    *int     `toml:"history_mb"`
		StatusPage   bool     `toml:"status_page"`
		Fleet        string   `toml:"fleet"`
		FleetPort    int      `toml:"fleet_port"`
		Tailnet      bool     `toml:"tailnet"`
		TailnetName  string   `toml:"tailnet_name"`
		TailnetAllow []string `toml:"tailnet_allow"`
		Job          []*Job   `toml:"job"`
	}
	md, err := toml.Decode(string(data), &file)
	if err != nil || len(file.Job) == 0 {
		return parseCrontab(data, target, taken)
	}
	if u := md.Undecoded(); len(u) > 0 {
		return nil, []string{fmt.Sprintf("unknown keys in the file: %v", u)}
	}
	if file.Notify != "" || file.CheckUpdates != nil || file.AutoUpdate || file.HistoryDays != nil || file.HistoryMB != nil ||
		file.StatusPage || file.Fleet != "" || file.FleetPort != 0 || file.Tailnet || file.TailnetName != "" || len(file.TailnetAllow) > 0 {
		warnings = append(warnings, "top-level settings in the file (alerts, updates, history, fleet) were not imported; set them in Settings")
	}
	for _, j := range file.Job {
		j.notifyOwn = j.Notify
		if err := j.validate(); err != nil {
			warnings = append(warnings, fmt.Sprintf("job %q skipped: %v", j.Name, err))
			continue
		}
		if taken[j.Name] {
			old := j.Name
			for i := 2; taken[j.Name]; i++ {
				j.Name = fmt.Sprintf("%s-%d", old, i)
			}
			warnings = append(warnings, fmt.Sprintf("job %q already exists, imported as %q", old, j.Name))
		}
		taken[j.Name] = true
		jobs = append(jobs, j)
	}
	return jobs, warnings
}

func importCmd(path, src, target string) error {
	data, untrusted, err := readSource(src)
	if err != nil {
		return err
	}
	if target == "" {
		target = "local"
		if strings.HasPrefix(src, "ssh://") {
			target = src // jobs keep running where their crontab came from
		}
	}
	var jobs []*Job
	err = updateConfig(path, func(_ *globals, existing []*Job) ([]*Job, error) {
		taken := map[string]bool{}
		for _, j := range existing {
			taken[j.Name] = true
		}
		var warnings []string
		jobs, warnings = parseImport(data, target, taken)
		for _, w := range warnings {
			fmt.Fprintln(os.Stderr, "warning:", w)
		}
		if len(jobs) == 0 {
			return nil, errors.New("no jobs found to import")
		}
		for _, j := range jobs {
			j.Paused = j.Paused || untrusted
		}
		lifted, err := liftSecrets(jobs, true) // credentials in the file go to the secret store, not the config
		for _, n := range lifted {
			fmt.Fprintf(os.Stderr, "a credential in the file was saved as the secret %s\n", n)
		}
		if err != nil {
			return nil, err
		}
		return append(existing, jobs...), nil
	})
	if err != nil {
		return err
	}
	for _, j := range jobs {
		fmt.Printf("+ %-24s %-20s %s\n", j.Name, truncate(j.scheduleText(), 20), j.displayTarget())
	}
	fmt.Printf("imported %d jobs into %s\n", len(jobs), path)
	if untrusted {
		fmt.Println("they came from a URL or pipe, so they are paused: review them in the dashboard (cronhop open), then remove paused")
	}
	return nil
}
