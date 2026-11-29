package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// releaseAPI is GitHub's public "latest release" endpoint. Only the version comes back; nothing about the user is sent.
var releaseAPI = "https://api.github.com/repos/h4ux/cronhop/releases/latest"

type updateInfo struct {
	Current   string    `json:"current"`
	Latest    string    `json:"latest,omitempty"`
	URL       string    `json:"url,omitempty"` // release notes
	Available bool      `json:"available"`
	CheckedAt time.Time `json:"checked_at,omitzero"`
	Error     string    `json:"error,omitempty"`
	How       string    `json:"how"`                 // the command that updates this install
	Notified  string    `json:"notified,omitempty"`  // version we already sent a desktop notification for
	AutoTried time.Time `json:"auto_tried,omitzero"` // last automatic install attempt that failed
}

func updatePath() string { return filepath.Join(stateDir(), "update.json") }

// readUpdateInfo returns the last check's result, refreshed for this binary's version.
func readUpdateInfo() updateInfo {
	var u updateInfo
	if b, err := os.ReadFile(updatePath()); err == nil {
		json.Unmarshal(b, &u)
	}
	u.Current, u.How = version, howToUpdate()
	u.Available = u.Latest != "" && newer(u.Latest, version)
	return u
}

func saveUpdateInfo(u updateInfo) {
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return
	}
	b, _ := json.MarshalIndent(u, "", "  ")
	os.WriteFile(updatePath(), b, 0o600)
}

// checkUpdate asks GitHub for the latest release and saves the result.
func checkUpdate(ctx context.Context) updateInfo {
	u := readUpdateInfo()
	u.CheckedAt, u.Error = time.Now(), ""
	latest, url, err := fetchLatest(ctx)
	if err != nil {
		u.Error = err.Error()
	} else {
		u.Latest, u.URL = latest, url
		u.Available = newer(latest, version)
	}
	saveUpdateInfo(u)
	return u
}

func fetchLatest(ctx context.Context) (tag, url string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releaseAPI, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "cronhop")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("couldn't reach GitHub: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("GitHub answered %s", resp.Status)
	}
	var r struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil || parseVersion(r.TagName) == nil {
		return "", "", errors.New("unexpected answer from GitHub")
	}
	return r.TagName, r.HTMLURL, nil
}

// parseVersion reads v1.2.3 (a -suffix is ignored); nil if it isn't a version, e.g. a "dev" build.
func parseVersion(v string) []int {
	v, _, _ = strings.Cut(strings.TrimPrefix(strings.TrimSpace(v), "v"), "-")
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return nil
	}
	out := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil
		}
		out[i] = n
	}
	return out
}

// newer reports whether version a is newer than b. Dev builds never see updates.
func newer(a, b string) bool {
	x, y := parseVersion(a), parseVersion(b)
	if x == nil || y == nil {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}

// howToUpdate is the command that updates this install, based on where the binary lives.
func howToUpdate() string {
	exe, _ := os.Executable()
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	if strings.Contains(exe, ".app/Contents/MacOS/") {
		return "brew upgrade --cask cronhop-app (or download Cronhop.app from the release page)"
	}
	if strings.Contains(exe, "/Cellar/") || strings.Contains(exe, "/homebrew/") || strings.Contains(exe, "/linuxbrew/") {
		return "brew upgrade cronhop"
	}
	return "curl -fsSL https://raw.githubusercontent.com/h4ux/cronhop/main/install.sh | sh"
}

// updateLoop checks for a new release once a day (if enabled in the config) and sends one desktop
// notification per new version, or installs it when auto_update is on. Hourly ticks make up for a computer that slept through the day.
func updateLoop(ctx context.Context, path string) {
	tick := func() {
		g := readGlobals(path)
		if !g.updatesOn() || parseVersion(version) == nil {
			return
		}
		u := readUpdateInfo()
		if time.Since(u.CheckedAt) >= 24*time.Hour {
			if u = checkUpdate(ctx); u.Error != "" {
				log.Printf("update check: %s", u.Error)
				return
			}
		}
		// Installing waits for running jobs (checked hourly), and a failed attempt waits a day.
		if g.AutoUpdate && u.Available && !anyJobRunning() && time.Since(u.AutoTried) > 24*time.Hour {
			desktopNotify("Updating cronhop to " + u.Latest + "…")
			if err := installUpdate(ctx, u.Latest, true); err != nil {
				log.Printf("auto-update to %s: %v", u.Latest, err)
				u.AutoTried, u.Error = time.Now(), "automatic update failed: "+err.Error()
				saveUpdateInfo(u)
				desktopNotify("cronhop couldn't update itself: " + err.Error() + ". Update with: " + u.How)
			}
			return // brew is upgrading in the background, or this process was replaced
		}
		if u.Available && u.Notified != u.Latest {
			desktopNotify(fmt.Sprintf("cronhop %s is available. Update with: %s", u.Latest, u.How))
			u.Notified = u.Latest
			saveUpdateInfo(u)
		}
	}
	tick()
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			tick()
		}
	}
}
