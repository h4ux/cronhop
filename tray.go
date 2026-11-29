package main

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"fyne.io/systray"
)

const recentSlots = 5
const machineSlots = 12

type trayJob struct {
	item, run, pause, logs *systray.MenuItem
	recent                 [recentSlots]*systray.MenuItem
}

// tray shows the menu bar app and serves the dashboard (on 127.0.0.1:8787 unless webAddr says otherwise).
// It also schedules jobs, unless a service already does, in which case it's a view and control panel only.
// fresh means the config was just created: the dashboard opens so a new user sees where to start.
func tray(path, webAddr string, fresh bool) error {
	if webAddr == "" {
		webAddr, webAnyPort = "127.0.0.1:8787", true
	}
	os.Remove(webURLPath()) // so we never open a stale address
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		if err := serve(ctx, path, webAddr, false); err != nil {
			log.Printf("cronhop: %v", err)
		}
		close(done)
	}()
	if fresh {
		go func() {
			for i := 0; i < 50; i++ {
				if u, err := dashboardURL(""); err == nil {
					openPath(u)
					return
				}
				time.Sleep(100 * time.Millisecond)
			}
		}()
	}
	systray.Run(func() { trayReady(ctx, path) }, cancel)
	<-done // let running jobs finish and be recorded
	return nil
}

func trayReady(ctx context.Context, path string) {
	if runtime.GOOS == "darwin" {
		systray.SetTemplateIcon(renderIcon(44, true), renderIcon(44, true))
	} else {
		systray.SetIcon(renderIcon(64, false))
	}
	systray.SetTooltip("cronhop")

	var names []string
	var items map[string]*trayJob
	var header, pauseAll, updItem, machinesItem *systray.MenuItem
	var machineItems [machineSlots]*systray.MenuItem
	var fleetMu sync.Mutex
	var fleetNames []string // what the machine slots show, for their clicks
	fleetBusy := false
	stop := make(chan struct{})

	build := func(jobs []*Job) {
		close(stop) // ends the click loops of the previous menu
		stop = make(chan struct{})
		systray.ResetMenu()
		items = map[string]*trayJob{}
		names = names[:0]
		header = systray.AddMenuItem("cronhop", "")
		header.Disable()
		dash := func(view string) func() {
			return func() {
				if u, err := dashboardURL(view); err == nil {
					openPath(u)
				} else {
					desktopNotify(err.Error())
				}
			}
		}
		onClick(stop, systray.AddMenuItem("Open cronhop…", "Jobs, history and settings"), dash(""))
		onClick(stop, systray.AddMenuItem("New job…", ""), dash("new"))
		onClick(stop, systray.AddMenuItem("Import crontab…", ""), dash("import"))
		onClick(stop, systray.AddMenuItem("Secrets…", "Tokens and passwords your jobs use"), dash("secrets"))
		// The fleet's machines, on the controller: each opens the dashboard on that machine.
		machinesItem = systray.AddMenuItem("Machines", "Other computers in the fleet")
		onClick(stop, machinesItem.AddSubMenuItem("This machine", ""), dash(""))
		for i := range machineItems {
			machineItems[i] = machinesItem.AddSubMenuItem("", "")
			machineItems[i].Hide()
			onClick(stop, machineItems[i], func() {
				fleetMu.Lock()
				name := ""
				if i < len(fleetNames) {
					name = fleetNames[i]
				}
				fleetMu.Unlock()
				if name != "" {
					dash("machine:" + url.QueryEscape(name))()
				}
			})
		}
		machinesItem.AddSeparator()
		onClick(stop, machinesItem.AddSubMenuItem("Add a machine…", "Settings → Fleet"), dash("settings"))
		machinesItem.Hide()
		systray.AddSeparator()
		for _, j := range jobs {
			names = append(names, j.Name)
			t := &trayJob{item: systray.AddMenuItem(j.Name, j.displayTarget())}
			t.run = t.item.AddSubMenuItem("Run now", "")
			t.pause = t.item.AddSubMenuItem("Pause", "")
			t.logs = t.item.AddSubMenuItem("Show last log", "")
			t.item.AddSeparator()
			hdr := t.item.AddSubMenuItem("Recent runs", "")
			hdr.Disable()
			for i := range t.recent {
				t.recent[i] = t.item.AddSubMenuItem("", "")
				t.recent[i].Disable()
				t.recent[i].Hide()
			}
			items[j.Name] = t
			name := j.Name
			onClick(stop, t.run, func() { trayRun(ctx, path, name) })
			onClick(stop, t.pause, func() {
				setPaused(name, "manual", readPaused()[name] == "")
			})
			onClick(stop, t.logs, func() {
				if r, ok := mustLastRuns()[name]; ok {
					openPath(r.Log)
				}
			})
		}
		if len(jobs) > 0 {
			systray.AddSeparator()
		}
		pauseAll = systray.AddMenuItem("Pause all", "")
		onClick(stop, pauseAll, func() {
			jobs, _ := loadConfig(path)
			paused := readPaused()
			anyActive := slices.ContainsFunc(jobs, func(j *Job) bool { return paused[j.Name] == "" })
			for _, j := range jobs {
				setPaused(j.Name, "manual", anyActive)
			}
		})
		onClick(stop, systray.AddMenuItem("Settings…", ""), dash("settings"))
		updItem = systray.AddMenuItem("Check for updates", "")
		onClick(stop, updItem, func() {
			u := readUpdateInfo()
			if !u.Available {
				u = checkUpdate(ctx)
			}
			switch {
			case u.Error != "":
				desktopNotify("Couldn't check for updates: " + u.Error)
			case u.Available:
				desktopNotify(fmt.Sprintf("cronhop %s is available. Update with: %s", u.Latest, u.How))
				dash("settings")()
			default:
				desktopNotify("cronhop " + u.Current + " is up to date.")
			}
		})
		if runtime.GOOS == "darwin" && !brewService() { // with brew services, brew owns starting at login
			login := systray.AddMenuItemCheckbox("Open at login", "Start cronhop when you log in", loginItemOn())
			onClick(stop, login, func() {
				if err := setLoginItem(!login.Checked()); err != nil {
					desktopNotify("Couldn't change Open at login: " + err.Error())
					return
				}
				if loginItemOn() {
					login.Check()
				} else {
					login.Uncheck()
				}
			})
		}
		onClick(stop, systray.AddMenuItem("Edit config file…", ""), func() { ensureConfig(path); openPath(path) })
		onClick(stop, systray.AddMenuItem("Open logs folder", ""), func() { openPath(filepath.Join(stateDir(), "logs")) })
		systray.AddSeparator()
		onClick(stop, systray.AddMenuItem("Quit cronhop", ""), systray.Quit)
	}

	refresh := func() {
		jobs, cfgErr := loadConfig(path)
		if cfgErr != nil {
			jobs = nil
		}
		var now []string
		for _, j := range jobs {
			now = append(now, j.Name)
		}
		if items == nil || !slices.Equal(now, names) {
			build(jobs)
		}
		runs, _ := readRuns()
		last := map[string]Run{}
		for _, r := range runs {
			last[r.Job] = r
		}
		paused := readPaused()
		failing, allPaused := 0, len(jobs) > 0
		for _, j := range jobs {
			t := items[j.Name]
			r, ran := last[j.Name]
			why := paused[j.Name]
			if j.Paused {
				why = "config"
			}
			if why == "" {
				allPaused = false
			}
			icon, when := "○", "never run"
			switch {
			case isRunning(j.Name):
				icon, when = "●", "running"
			case why != "":
				icon, when = "⏸", "paused"
			case ran && r.Skipped:
				icon, when = "–", "skipped "+ago(time.Since(r.Start))+" ago"
			case ran && r.OK:
				icon, when = "✓", ago(time.Since(r.Start))+" ago"
			case ran:
				icon, when = "✗", ago(time.Since(r.Start))+" ago"
				failing++
			}
			t.item.SetTitle(fmt.Sprintf("%s  %s   %s", icon, j.Name, when))
			if why != "" {
				t.pause.SetTitle("Resume")
			} else {
				t.pause.SetTitle("Pause")
			}
			// newest first
			k := 0
			for i := len(runs) - 1; i >= 0 && k < recentSlots; i-- {
				if runs[i].Job != j.Name {
					continue
				}
				rr := runs[i]
				res := "✓ " + rr.End.Sub(rr.Start).Round(time.Millisecond).String()
				if rr.Skipped {
					res = "– skipped (condition not met)"
				}
				if !rr.OK {
					res = "✗ " + truncate(rr.Error, 40)
				}
				t.recent[k].SetTitle(rr.Start.Format("Jan 02 15:04") + "   " + res)
				t.recent[k].Show()
				k++
			}
			for ; k < recentSlots; k++ {
				t.recent[k].Hide()
			}
		}
		switch {
		case cfgErr != nil:
			header.SetTitle("Config error: " + truncate(cfgErr.Error(), 60))
		default:
			header.SetTitle(fmt.Sprintf("cronhop %s · %d jobs", strings.TrimPrefix(version, "v"), len(jobs)))
		}
		if readGlobals(path).fleetRole() != "controller" {
			machinesItem.Hide()
		} else {
			machinesItem.Show()
			fleetMu.Lock()
			if !fleetBusy { // finding machines can take seconds; never hold up the menu for it
				fleetBusy = true
				go func() {
					peers, _ := fleetPeers(ctx)
					fleetMu.Lock()
					defer fleetMu.Unlock()
					fleetBusy = false
					fleetNames = fleetNames[:0]
					for i, it := range machineItems {
						if i >= len(peers) {
							it.Hide()
							continue
						}
						p := peers[i]
						fleetNames = append(fleetNames, p.Name)
						state := "online"
						switch {
						case p.Error != "":
							state = "not letting this Mac in"
						case !p.Online:
							state = "offline"
						}
						it.SetTitle(fmt.Sprintf("%s   %s · %s", p.Name, p.Via, state))
						it.Show()
					}
				}()
			}
			fleetMu.Unlock()
		}
		if u := readUpdateInfo(); u.Available {
			updItem.SetTitle("Update available: " + u.Latest + "…")
		} else {
			updItem.SetTitle("Check for updates")
		}
		if allPaused {
			pauseAll.SetTitle("Resume all")
		} else {
			pauseAll.SetTitle("Pause all")
		}
		switch {
		case cfgErr != nil || failing > 0:
			systray.SetTitle("!")
			systray.SetTooltip(fmt.Sprintf("cronhop: %d failing", failing))
		default:
			systray.SetTitle("")
			systray.SetTooltip("cronhop")
		}
	}

	refresh()
	go func() {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				refresh()
			}
		}
	}()
}

// trayRun starts a job from the tray. It runs in this process, even if a service does the scheduling.
func trayRun(ctx context.Context, path, name string) {
	j, err := findJobByName(path, name)
	if err != nil {
		desktopNotify(err.Error())
		return
	}
	if !startRun(ctx, j) {
		desktopNotify(name + " is already running")
	}
}

func onClick(stop chan struct{}, item *systray.MenuItem, f func()) {
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-item.ClickedCh:
				f()
			}
		}
	}()
}

func mustLastRuns() map[string]Run {
	m, _ := lastRuns()
	return m
}

// openPath opens a file, folder or URL with the desktop's default app.
func openPath(p string) {
	opener, args := "xdg-open", []string{p}
	if runtime.GOOS == "darwin" {
		opener = "open"
		if !strings.HasPrefix(p, "http") && filepath.Ext(p) != "" {
			args = []string{"-t", p} // text files in the default text editor
		}
	}
	cmd := exec.Command(opener, args...)
	if err := cmd.Start(); err != nil {
		log.Printf("open %s: %v", p, err)
		return
	}
	go cmd.Wait() // reap it

}

func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
