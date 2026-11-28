package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// System cron jobs are the ones the machine's own cron runs (crontab -e, /etc/crontab, /etc/cron.d, cron.daily...).
// cronhop shows them read-only, marked as managed by the system, and can take them over.

type sysCron struct {
	ID       string    `json:"id"`
	Source   string    `json:"source"` // "crontab (you)", "/etc/crontab", "/etc/cron.d/x", "/etc/cron.daily"
	User     string    `json:"user,omitempty"`
	Schedule string    `json:"schedule"`
	Command  string    `json:"command"`
	Next     time.Time `json:"next,omitzero"`
	Movable  bool      `json:"movable"` // your own crontab: cronhop can move it (and comment out the line)
	line     string
}

// systemDirs are vars so tests can point them at a temp dir.
var (
	sysCrontab   = "/etc/crontab"
	sysCronD     = "/etc/cron.d"
	sysCronParts = "/etc"
	userCrontab  = func() ([]byte, error) {
		out, err := exec.Command("crontab", "-l").Output()
		if err != nil { // "no crontab for user" is not an error
			return nil, nil
		}
		return out, nil
	}
)

func systemCrons() []sysCron {
	var all []sysCron
	if b, _ := userCrontab(); b != nil {
		all = append(all, parseSysCrontab(b, "crontab (you)", false, true)...)
	}
	if b, err := os.ReadFile(sysCrontab); err == nil {
		all = append(all, parseSysCrontab(b, sysCrontab, true, false)...)
	}
	if ents, err := os.ReadDir(sysCronD); err == nil {
		for _, e := range ents {
			// cron itself ignores names with dots (backup files etc.)
			if e.IsDir() || strings.ContainsAny(e.Name(), ".~") {
				continue
			}
			p := filepath.Join(sysCronD, e.Name())
			if b, err := os.ReadFile(p); err == nil {
				all = append(all, parseSysCrontab(b, p, true, false)...)
			}
		}
	}
	if runtime.GOOS == "linux" {
		for _, period := range []string{"hourly", "daily", "weekly", "monthly"} {
			dir := filepath.Join(sysCronParts, "cron."+period)
			ents, _ := os.ReadDir(dir)
			for _, e := range ents {
				if e.IsDir() || strings.HasPrefix(e.Name(), ".") || e.Name() == "0anacron" {
					continue
				}
				p := filepath.Join(dir, e.Name())
				all = append(all, sysCron{Source: dir, User: "root", Schedule: "@" + period, Command: p, line: p})
			}
		}
	}
	now := time.Now()
	for i := range all {
		c := &all[i]
		if s, err := parser.Parse(c.Schedule); err == nil {
			c.Next = s.Next(now)
		}
		h := sha256.Sum256([]byte(c.Source + "\x00" + c.line))
		c.ID = hex.EncodeToString(h[:8])
	}
	sort.SliceStable(all, func(i, k int) bool { return all[i].Movable && !all[k].Movable }) // yours first
	return all
}

// parseSysCrontab reads crontab lines; system files (/etc/crontab, cron.d) have a user field after the schedule.
func parseSysCrontab(data []byte, source string, hasUser, movable bool) []sysCron {
	var out []sysCron
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		f := strings.Fields(line)
		n := 5
		if strings.HasPrefix(f[0], "@") {
			n = 1
		} else if strings.Contains(f[0], "=") {
			continue // SHELL=, PATH=, MAILTO=
		}
		if f[0] == "@reboot" || len(f) < n+1 || hasUser && len(f) < n+2 {
			continue
		}
		c := sysCron{Source: source, Schedule: strings.Join(f[:n], " "), Movable: movable, line: line}
		rest := afterFields(line, n)
		if hasUser {
			c.User = f[n]
			rest = afterFields(rest, 1)
		}
		c.Command = rest
		// run-parts lines in /etc/crontab are what runs cron.daily etc., which are listed on their own
		if hasUser && strings.Contains(rest, "run-parts") {
			continue
		}
		out = append(out, c)
	}
	return out
}

// adoptSysCron makes a cronhop job from a system cron entry. With move (your own crontab only), the original
// line is commented out so it doesn't run twice. Copies of other entries start paused, as they still run.
func adoptSysCron(path, id string, move bool) (*Job, error) {
	var c *sysCron
	for _, x := range systemCrons() {
		if x.ID == id {
			c = &x
			break
		}
	}
	if c == nil {
		return nil, errors.New("that system cron job is gone; reload")
	}
	if move && !c.Movable {
		return nil, errors.New("only entries in your own crontab can be moved; copy this one instead")
	}
	var j *Job
	err := updateConfig(path, func(_ *globals, jobs []*Job) ([]*Job, error) {
		taken := map[string]bool{}
		for _, x := range jobs {
			taken[x.Name] = true
		}
		j = &Job{Name: jobName(c.Command, taken), Schedule: c.Schedule, Target: "local", Command: c.Command, Paused: !move}
		if err := j.validate(); err != nil {
			return nil, err
		}
		return append(jobs, j), nil
	})
	if err != nil || !move {
		return j, err
	}
	return j, commentOutCrontab(c.line, j.Name)
}

// commentOutCrontab disables one line of your crontab, keeping it as a comment.
func commentOutCrontab(line, job string) error {
	b, _ := userCrontab()
	var out bytes.Buffer
	done := false
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		if !done && strings.TrimSpace(sc.Text()) == line {
			fmt.Fprintf(&out, "# moved to cronhop (job %s): %s\n", job, sc.Text())
			done = true
			continue
		}
		out.WriteString(sc.Text() + "\n")
	}
	if !done {
		return errors.New("the job was added, but the crontab line changed meanwhile; remove it with crontab -e")
	}
	cmd := exec.Command("crontab", "-")
	cmd.Stdin = &out
	if msg, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("the job was added, but updating your crontab failed (%v: %s); remove the line with crontab -e", err, strings.TrimSpace(string(msg)))
	}
	return nil
}
