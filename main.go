// Command cronhop runs cron jobs locally, over SSH, or as HTTP calls.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	_ "time/tzdata" // timezone works on minimal Linux hosts without /usr/share/zoneinfo
)

var version = "dev" // set at build time

const usage = `cronhop: cron jobs for local, SSH and HTTP targets

Usage:
  cronhop open [new|import|settings]
                                  open the dashboard in your browser (plain "cronhop" does too)
  cronhop tray [--web ADDR]       menu bar app + dashboard on 127.0.0.1:8787
                                  (also schedules, unless a service already does)
  cronhop daemon [--web ADDR]     run the scheduler in the foreground (servers, services)
                                  --web 127.0.0.1:8787 adds the web UI
  cronhop install [--web ADDR]    start at login/boot: launchd on macOS, systemd on Linux
  cronhop uninstall               remove that service (keeps config and history)
  cronhop web-token               print the web UI access token
  cronhop update [install]         check for a new version, or install it (auto_update = true does that daily)
  cronhop list                    show jobs, last result and next run
  cronhop run <job>               run a job now (works even when paused)
  cronhop next <job> [n]          show the next n run times (default 5)
  cronhop pause <job>             stop scheduling a job
  cronhop resume <job>            schedule it again (also clears an auto-pause)
  cronhop history [job]           show recent runs
  cronhop logs <job>              print the latest run's output
  cronhop import [--target T] <file|url|ssh://host|->
                                  import crontab lines (e.g. curl -s URL | cronhop import -)
  cronhop export [file]           write your jobs to share or back up (credentials left out)
  cronhop secret [list|set NAME|rm NAME|lift]
                                  secrets for {{secret.NAME}} in jobs (macOS Keychain, or a private file);
                                  lift moves tokens typed into job headers into secrets
  cronhop system                  list the machine's own cron jobs (crontab, /etc/cron.d...)
  cronhop fleet                   this machine's place in the fleet; join, controller, scan, port, acl, add, rm, allow, leave, reset
                                  join your Tailscale network to manage every machine's cronhop from one dashboard
  cronhop edit                    open the config in $EDITOR
  cronhop version

Config: $CRONHOP_CONFIG or ~/.config/cronhop/jobs.toml
`

func main() {
	if len(os.Args) == 2 && strings.HasPrefix(os.Args[1], "-psn_") { // older macOS adds this when Finder opens an app
		os.Args = os.Args[:1]
	}
	if len(os.Args) < 2 {
		if openDashboard("") == nil { // plain `cronhop` opens the dashboard when it's running
			return
		}
		if inAppBundle() { // Cronhop.app opened from Finder or Spotlight: be the menu bar app
			os.Args = append(os.Args, "tray")
		}
	}
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err := dispatch(os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "cronhop:", err)
		os.Exit(1)
	}
}

func dispatch(cmd string, args []string) error {
	path := configPath()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	webFlag := func() (string, error) {
		fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
		web := fs.String("web", "", "serve the web UI on this address, e.g. 127.0.0.1:8787")
		if err := fs.Parse(args); err != nil {
			return "", err
		}
		if fs.NArg() > 0 {
			return "", fmt.Errorf("unexpected argument %q", fs.Arg(0))
		}
		return *web, nil
	}

	switch cmd {
	case "daemon":
		web, err := webFlag()
		if err != nil {
			return err
		}
		if err := ensureConfig(path); err != nil {
			return err
		}
		return serve(ctx, path, web, true)
	case "tray":
		web, err := webFlag()
		if err != nil {
			return err
		}
		_, statErr := os.Stat(path)
		if err := ensureConfig(path); err != nil {
			return err
		}
		stop() // the tray handles quitting itself
		return tray(path, web, os.IsNotExist(statErr))
	case "open":
		view := ""
		if len(args) > 0 {
			view = args[0]
		}
		return openDashboard(view)
	case "install":
		web, err := webFlag()
		if err != nil {
			return err
		}
		return installService(path, web)
	case "uninstall":
		return uninstallService()
	case "update":
		u := checkUpdate(ctx)
		if len(args) > 0 && args[0] == "install" {
			if u.Error != "" || !u.Available {
				fmt.Printf("nothing to install: you have %s. %s\n", u.Current, u.Error)
				return nil
			}
			fmt.Printf("installing cronhop %s...\n", u.Latest)
			if err := installUpdate(ctx, u.Latest, false); err != nil {
				return err
			}
			if strings.HasPrefix(u.How, "brew") {
				fmt.Println("brew is upgrading it in the background; the service restarts when it's done (log: " + filepath.Join(stateDir(), "update.log") + ")")
			} else {
				fmt.Println("installed. Restart cronhop to run it (on Linux: systemctl restart cronhop, or systemctl --user restart cronhop)")
			}
			return nil
		}
		switch {
		case u.Error != "":
			return errors.New(u.Error)
		case u.Available:
			fmt.Printf("cronhop %s is available (you have %s).\nUpdate with: %s\nWhat's new: %s\n", u.Latest, u.Current, u.How, u.URL)
		default:
			fmt.Printf("cronhop %s is up to date.\n", u.Current)
		}
		return nil
	case "web-token":
		t, err := webToken()
		if err == nil {
			fmt.Println(t)
		}
		return err
	case "list", "ls":
		return listCmd(path)
	case "run":
		j, err := findJob(path, args)
		if err != nil {
			return err
		}
		if r := runJob(ctx, j, os.Stdout); !r.OK {
			return errors.New(r.Error)
		}
		return nil
	case "next":
		n := 5
		if len(args) == 2 {
			if _, err := fmt.Sscan(args[1], &n); err != nil || n < 1 || n > 100 {
				return errors.New("n must be a number from 1 to 100")
			}
			args = args[:1]
		}
		j, err := findJob(path, args)
		if err != nil {
			return err
		}
		t := time.Now()
		for i := 0; i < n; i++ {
			t = j.sched.Next(t)
			fmt.Println(t.Format("Mon Jan 02 2006 15:04 MST"))
		}
		return nil
	case "pause", "resume":
		j, err := findJob(path, args)
		if err != nil {
			return err
		}
		if cmd == "resume" {
			return resumeJob(path, j)
		}
		return setPaused(j.Name, "manual", true)
	case "history":
		job := ""
		if len(args) > 0 {
			job = args[0]
		}
		return historyCmd(job)
	case "logs":
		if len(args) != 1 {
			return errors.New("usage: cronhop logs <job>")
		}
		last, err := lastRuns()
		if err != nil {
			return err
		}
		r, ok := last[args[0]]
		if !ok {
			return fmt.Errorf("no runs of %q yet", args[0])
		}
		f, err := os.Open(r.Log)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(os.Stdout, f)
		return err
	case "import":
		fs := flag.NewFlagSet("import", flag.ContinueOnError)
		target := fs.String("target", "", `where imported jobs run: "local" or ssh://user@host (default: the source host, or local)`)
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return errors.New("usage: cronhop import [--target T] <file|url|ssh://host|->")
		}
		return importCmd(path, fs.Arg(0), *target)
	case "edit":
		return editCmd(path)
	case "export":
		return exportCmd(path, args)
	case "secret", "secrets":
		return secretCmd(path, args)
	case "system":
		return systemCmd()
	case "fleet", "tailnet":
		return fleetCmd(ctx, path, args)
	case "version":
		fmt.Println("cronhop", version)
		return nil
	case "_iconset": // used by the release build to make Cronhop.app's icon
		if len(args) != 1 {
			return errors.New("usage: cronhop _iconset DIR.iconset")
		}
		return writeIconset(args[0])
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	}
	return fmt.Errorf("unknown command %q (try cronhop help)", cmd)
}

func openDashboard(view string) error {
	u, err := dashboardURL(view)
	if err != nil {
		return err
	}
	openPath(u)
	fmt.Println("Opened the cronhop dashboard. Not on a desktop? Open this address:\n" + u)
	return nil
}

func findJob(path string, args []string) (*Job, error) {
	if len(args) != 1 {
		return nil, errors.New("give exactly one job name")
	}
	return findJobByName(path, args[0])
}

func findJobByName(path, name string) (*Job, error) {
	jobs, err := loadConfig(path)
	if err != nil {
		return nil, err
	}
	for _, j := range jobs {
		if j.Name == name {
			return j, nil
		}
	}
	return nil, fmt.Errorf("no job named %q", name)
}

// ensureConfig creates the config with examples if it doesn't exist yet.
func ensureConfig(path string) error {
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(exampleConfig), 0o600)
}

func listCmd(path string) error {
	jobs, err := loadConfig(path)
	if err != nil {
		return err
	}
	last, err := lastRuns()
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSCHEDULE\tTARGET\tLAST\tNEXT")
	now := time.Now()
	paused := readPaused()
	for _, j := range jobs {
		status := "never"
		if r, ok := last[j.Name]; ok {
			status = result(r) + " " + ago(now.Sub(r.Start))
		}
		next := "never"
		if n := j.sched.Next(now); !n.IsZero() {
			next = "in " + ago(n.Sub(now))
		}
		if j.Paused {
			next = "paused (config)"
		} else if why := paused[j.Name]; why != "" {
			next = "paused (" + why + ")"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", j.Name, j.scheduleText(), j.displayTarget(), status, next)
	}
	return w.Flush()
}

func historyCmd(job string) error {
	runs, err := readRuns()
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "START\tJOB\tRESULT\tTOOK\tERROR")
	shown := 0
	for i := len(runs) - 1; i >= 0 && shown < 20; i-- {
		r := runs[i]
		if job != "" && r.Job != job {
			continue
		}
		shown++
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.Start.Format("Jan 02 15:04:05"), r.Job, result(r),
			r.End.Sub(r.Start).Round(time.Millisecond), r.Error)
	}
	return w.Flush()
}

func result(r Run) string {
	if r.Skipped {
		return "skipped"
	}
	if r.OK {
		return "ok"
	}
	return "FAIL"
}

func ago(d time.Duration) string {
	if d < 0 {
		d = -d
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func editCmd(path string) error {
	if err := ensureConfig(path); err != nil {
		return err
	}
	editor := os.Getenv("EDITOR")
	if editor == "" {
		editor = "vi"
	}
	cmd := exec.Command("/bin/sh", "-c", editor+` "$1"`, "sh", path) // $EDITOR may include flags
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	_, err := loadConfig(path)
	return err
}
