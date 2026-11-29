package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type apiFunc = func(h func(r *http.Request) (any, error)) http.HandlerFunc

// extraRoutes adds secrets, export, system cron, status page and fleet routes to the dashboard's API.
func extraRoutes(mux *http.ServeMux, path string, api apiFunc, readJSON func(*http.Request, any) error, authOK func(*http.Request) bool) {
	mux.Handle("GET /api/secrets", api(func(r *http.Request) (any, error) {
		jobs, _ := loadConfig(path)
		usedBy := map[string][]string{}
		for _, j := range jobs {
			for _, n := range j.usesSecrets() {
				if l := usedBy[n]; len(l) == 0 || l[len(l)-1] != j.Name {
					usedBy[n] = append(l, j.Name)
				}
			}
		}
		type item struct {
			Name    string   `json:"name"`
			UsedBy  []string `json:"used_by"`
			Missing bool     `json:"missing,omitempty"` // used by a job but not set
		}
		out := []item{}
		set := map[string]bool{}
		for _, n := range secretNames() {
			set[n] = true
			out = append(out, item{Name: n, UsedBy: usedBy[n]})
		}
		for n, by := range usedBy {
			if !set[n] {
				out = append(out, item{Name: n, UsedBy: by, Missing: true})
			}
		}
		store := "a private file in " + stateDir()
		if useKeychain() {
			store = "the macOS Keychain"
		}
		return map[string]any{"secrets": out, "store": store}, nil
	}))
	mux.Handle("PUT /api/secrets/{name}", api(func(r *http.Request) (any, error) {
		var in struct{ Value string }
		if err := readJSON(r, &in); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, setSecret(r.PathValue("name"), in.Value)
	}))
	// A value is shown only when asked for, and never through the fleet (see fleetBlocked).
	mux.Handle("GET /api/secrets/{name}/value", api(func(r *http.Request) (any, error) {
		if !slices.Contains(secretNames(), r.PathValue("name")) {
			return nil, fmt.Errorf("no secret named %s", r.PathValue("name"))
		}
		v, err := getSecret(r.PathValue("name"))
		return map[string]string{"value": v}, err
	}))
	mux.Handle("DELETE /api/secrets/{name}", api(func(r *http.Request) (any, error) {
		return map[string]bool{"ok": true}, deleteSecret(r.PathValue("name"))
	}))
	// POST /api/secrets/lift moves credentials written straight into jobs into the secret store.
	mux.Handle("POST /api/secrets/lift", api(func(r *http.Request) (any, error) {
		names, err := liftConfigSecrets(path)
		return map[string]any{"secrets": names}, err
	}))

	mux.Handle("GET /api/export", api(func(r *http.Request) (any, error) {
		b, notes, err := exportConfig(path)
		return map[string]any{"text": string(b), "notes": notes}, err
	}))

	mux.Handle("GET /api/system-crons", api(func(r *http.Request) (any, error) { return systemCrons(), nil }))
	mux.Handle("POST /api/system-crons/{id}/{action}", api(func(r *http.Request) (any, error) {
		a := r.PathValue("action")
		if a != "move" && a != "copy" {
			return nil, errors.New("unknown action")
		}
		j, err := adoptSysCron(path, r.PathValue("id"), a == "move")
		if j == nil {
			return nil, err
		}
		return map[string]string{"name": j.Name}, err
	}))

	mux.Handle("GET /api/fleet/hello", api(func(r *http.Request) (any, error) { return fleetHello(), nil }))
	mux.Handle("GET /api/fleet", api(func(r *http.Request) (any, error) {
		g := readGlobals(path)
		fl.Lock()
		info := fl.info
		fl.Unlock()
		if info.Updated.IsZero() { // the fleet is served by the scheduling process; this may be a UI-only one
			info = readFleetInfo()
		}
		if info.Role != g.fleetRole() {
			info = fleetInfo{Role: g.fleetRole(), State: "starting"}
		}
		if st := tailscaleStatus(r.Context(), false); st != nil && info.Name == "" && info.Via != "tailcat" {
			info.Name = strings.TrimSuffix(st.Self.DNSName, ".")
		}
		var machines []string
		if g.fleetRole() == "controller" {
			cs, err := loadController()
			if err != nil {
				return nil, err
			}
			for _, m := range cs.Machines {
				machines = append(machines, m.Name)
			}
		}
		return map[string]any{"info": info, "allow": g.TailnetAllow, "tailcat_machines": machines, "port": fleetPort(), "default_port": defaultFleetPort}, nil
	}))
	mux.Handle("PUT /api/fleet", api(func(r *http.Request) (any, error) {
		var in struct {
			Role  string
			Allow []string
			Port  int
		}
		if err := readJSON(r, &in); err != nil {
			return nil, err
		}
		if in.Role != "" && in.Role != "controller" && in.Role != "member" {
			return nil, errors.New("pick controller, member or off")
		}
		if in.Port < 0 || in.Port > 65535 {
			return nil, errors.New("the fleet port is a number from 1 to 65535")
		}
		if in.Port > 0 && strconv.Itoa(in.Port) != fleetPort() {
			if err := portFree(r.Context(), strconv.Itoa(in.Port)); err != nil {
				return nil, err
			}
		}
		var allow []string
		for _, a := range in.Allow {
			if a = strings.TrimSpace(a); a != "" {
				allow = append(allow, a)
			}
		}
		err := updateConfig(path, func(g *globals, jobs []*Job) ([]*Job, error) {
			g.Fleet, g.Tailnet, g.TailnetAllow = in.Role, false, allow
			if in.Port > 0 {
				g.FleetPort = in.Port
				if strconv.Itoa(in.Port) == defaultFleetPort {
					g.FleetPort = 0
				}
			}
			return jobs, nil
		})
		forgetPeers()
		return map[string]bool{"ok": err == nil}, err
	}))
	// The Tailscale side of the fleet, for the setup steps in Settings → Fleet.
	mux.Handle("GET /api/fleet/tailscale", api(func(r *http.Request) (any, error) {
		memberTag := orDefault(strings.TrimSpace(r.URL.Query().Get("member_tag")), "tag:server")
		port := fleetPort()
		if p := r.URL.Query().Get("port"); p != "" { // preview a port before it's saved
			if n, err := strconv.Atoi(p); err == nil && n >= 1 && n <= 65535 {
				port = p
			}
		}
		out := map[string]any{"running": false, "controller_tag": controllerTag, "acl": fleetACL(memberTag, port), "member_tag": memberTag, "port": port}
		if st := tailscaleStatus(r.Context(), false); st != nil {
			var tags []string
			if st.Self.Tags != nil {
				tags = st.Self.Tags.AsSlice()
			}
			out["running"], out["name"], out["tags"] = true, strings.TrimSuffix(st.Self.DNSName, "."), tags
			out["has_tag"] = slices.Contains(tags, controllerTag)
		}
		return out, nil
	}))
	// Whether this machine could serve the fleet on a port (it's free, or the fleet already uses it here).
	mux.Handle("GET /api/fleet/port", api(func(r *http.Request) (any, error) {
		p := r.URL.Query().Get("port")
		if err := portFree(r.Context(), p); err != nil {
			return map[string]any{"free": false, "why": err.Error()}, nil
		}
		return map[string]any{"free": true}, nil
	}))
	// On a member: controllers on the tailnet, or that knocked here, and whether each may manage this machine.
	mux.Handle("GET /api/fleet/controllers", api(func(r *http.Request) (any, error) {
		allow := readGlobals(path).TailnetAllow
		found, err := findControllers(r.Context(), allow)
		if err != nil {
			return nil, err
		}
		return map[string]any{"controllers": append([]foundController{}, withKnocks(found, allow)...), "allow": append([]string{}, allow...)}, nil
	}))
	mux.Handle("POST /api/fleet/allow", api(func(r *http.Request) (any, error) {
		var in struct{ Name string }
		if err := readJSON(r, &in); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, setAllowed(path, in.Name, true)
	}))
	mux.Handle("DELETE /api/fleet/allow/{name}", api(func(r *http.Request) (any, error) {
		return map[string]bool{"ok": true}, setAllowed(path, r.PathValue("name"), false)
	}))
	mux.Handle("GET /api/fleet/candidates", api(func(r *http.Request) (any, error) {
		if readGlobals(path).fleetRole() != "controller" {
			return nil, errNotController()
		}
		return fleetCandidates(r.Context())
	}))
	mux.Handle("POST /api/fleet/machines", api(func(r *http.Request) (any, error) {
		var in struct{ Address, Name string }
		if err := readJSON(r, &in); err != nil {
			return nil, err
		}
		if readGlobals(path).fleetRole() != "controller" {
			return nil, errNotController()
		}
		name, err := addMachine(r.Context(), in.Address, in.Name)
		return map[string]string{"name": name}, err
	}))
	mux.Handle("DELETE /api/fleet/machines/{name}", api(func(r *http.Request) (any, error) {
		return map[string]bool{"ok": true}, removeMachine(r.PathValue("name"))
	}))
	mux.Handle("POST /api/fleet/reset", api(func(r *http.Request) (any, error) {
		if err := resetMember(); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return map[string]bool{"ok": true}, nil
	}))
	mux.Handle("GET /api/peers", api(func(r *http.Request) (any, error) { return fleetPeers(r.Context()) }))
	mux.HandleFunc("/api/peers/{peer}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(r) {
			http.Error(w, `{"error":"bad or missing token"}`, http.StatusUnauthorized)
			return
		}
		proxyPeer(w, r)
	})

	// The status page and badges are public (no token), so they're off unless status_page = true,
	// and show only job names and results: no commands, targets or output.
	statusOn := func(w http.ResponseWriter) bool {
		if !readGlobals(path).StatusPage {
			http.Error(w, "the status page is off (Settings → Status page)", http.StatusNotFound)
			return false
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		return true
	}
	mux.HandleFunc("GET /status.json", func(w http.ResponseWriter, r *http.Request) {
		if statusOn(w) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(publicStatus(path))
		}
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		if !statusOn(w) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src 'self'")
		w.Write(statusHTML(publicStatus(path)))
	})
	mux.HandleFunc("GET /badge/{file}", func(w http.ResponseWriter, r *http.Request) {
		name, ok := strings.CutSuffix(r.PathValue("file"), ".svg")
		if !ok {
			http.NotFound(w, r)
			return
		}
		if !statusOn(w) {
			return
		}
		for _, s := range publicStatus(path).Jobs {
			if s.Name == name {
				w.Header().Set("Content-Type", "image/svg+xml")
				w.Write(badgeSVG(name, s.Status))
				return
			}
		}
		http.NotFound(w, r)
	})
}

var hostLabelRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type jobStatus struct {
	Name   string    `json:"name"`
	Status string    `json:"status"` // ok, failing, paused, skipped, never
	Last   time.Time `json:"last,omitzero"`
	Uptime *float64  `json:"uptime_24h"`
}

type statusDoc struct {
	OK   bool        `json:"ok"` // no job failing
	Jobs []jobStatus `json:"jobs"`
	At   time.Time   `json:"at"`
}

func publicStatus(path string) statusDoc {
	jobs, _ := loadConfig(path)
	runs, _ := readRuns()
	paused := readPaused()
	now := time.Now()
	d := statusDoc{OK: true, At: now, Jobs: []jobStatus{}}
	last := map[string]Run{}
	for _, r := range runs {
		last[r.Job] = r
	}
	for _, j := range jobs {
		s := jobStatus{Name: j.Name, Status: "never", Uptime: computeStats(runs, j.Name, now).Uptime["24h"]}
		if r, ok := last[j.Name]; ok {
			s.Last = r.Start
			switch {
			case r.Skipped:
				s.Status = "skipped"
			case r.OK:
				s.Status = "ok"
			default:
				s.Status, d.OK = "failing", false
			}
		}
		if j.Paused || paused[j.Name] != "" {
			s.Status = "paused"
		}
		d.Jobs = append(d.Jobs, s)
	}
	return d
}

var statusColor = map[string]string{"ok": "#16a34a", "failing": "#dc2626", "paused": "#d97706", "skipped": "#6b7280", "never": "#6b7280"}

func badgeSVG(label, status string) []byte {
	// approximate text widths: 6.5px a character at 11px Verdana
	lw, sw := 10+len(label)*13/2, 10+len(status)*13/2
	label, c := html.EscapeString(label), statusColor[status]
	return fmt.Appendf(nil, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="20" role="img" aria-label="%s: %s">`+
		`<rect width="%d" height="20" fill="#555"/><rect x="%d" width="%d" height="20" fill="%s"/>`+
		`<g fill="#fff" font-family="Verdana,sans-serif" font-size="11"><text x="5" y="14">%s</text><text x="%d" y="14">%s</text></g></svg>`,
		lw+sw, label, status, lw, lw, sw, c, label, lw+5, status)
}

func statusHTML(d statusDoc) []byte {
	var b strings.Builder
	head := "All jobs healthy"
	if !d.OK {
		head = "Some jobs are failing"
	}
	fmt.Fprintf(&b, `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>cronhop status</title>
<style>body{font:15px system-ui,sans-serif;max-width:640px;margin:40px auto;padding:0 16px;color:#111}h1{font-size:22px}
.row{display:flex;justify-content:space-between;gap:12px;padding:10px 0;border-bottom:1px solid #e5e7eb;flex-wrap:wrap}
.s{font-weight:600}.m{color:#6b7280;font-size:13px}@media(prefers-color-scheme:dark){body{background:#0b0d12;color:#e5e7eb}.row{border-color:#1f2430}}</style>
<h1>%s</h1>`, head)
	for _, j := range d.Jobs {
		up := ""
		if j.Uptime != nil {
			up = fmt.Sprintf(" · %.4g%% in 24h", *j.Uptime)
		}
		last := "never ran"
		if !j.Last.IsZero() {
			last = "last run " + j.Last.Format("Jan 2 15:04")
		}
		fmt.Fprintf(&b, `<div class="row"><span>%s</span><span><span class="s" style="color:%s">%s</span> <span class="m">%s%s</span></span></div>`,
			html.EscapeString(j.Name), statusColor[j.Status], j.Status, last, up)
	}
	fmt.Fprintf(&b, `<p class="m">Updated %s · <a href="status.json">JSON</a></p>`, d.At.Format("Jan 2 15:04:05"))
	return []byte(b.String())
}

// exportConfig returns the jobs as a cronhop file to share or back up: credentials become {{secret.NAME}},
// passwords in URLs and alert webhooks are removed.
func exportConfig(path string) ([]byte, []string, error) {
	jobs, err := loadConfig(path)
	if err != nil {
		return nil, nil, err
	}
	names, err := liftSecrets(jobs, false)
	if err != nil {
		return nil, nil, err
	}
	var notes []string
	for _, n := range names {
		notes = append(notes, "a credential was replaced by {{secret."+n+"}}")
	}
	scrub := func(target string) string {
		if u, err := url.Parse(target); err == nil && u.User != nil {
			if _, has := u.User.Password(); has {
				u.User = url.UserPassword(u.User.Username(), "REPLACE_ME")
				notes = append(notes, "a password in "+u.Redacted()+" was replaced by REPLACE_ME")
				return u.String()
			}
		}
		return target
	}
	for _, j := range jobs {
		j.Target = scrub(j.Target)
		if j.When != nil {
			j.When.Target = scrub(j.When.Target)
		}
		if j.notifyOwn != "" {
			j.notifyOwn = ""
			notes = append(notes, "the alert webhook of "+j.Name+" was left out")
		}
	}
	var all []string
	for _, j := range jobs {
		all = append(all, j.usesSecrets()...)
	}
	slices.Sort(all)
	all = slices.Compact(all)
	header := "# cronhop jobs, exported " + time.Now().Format("2006-01-02") + ". Import with: cronhop import <this file>\n"
	if len(all) > 0 {
		header += "# Secrets this file needs (set them with `cronhop secret set NAME` or in Settings → Secrets):\n"
		for _, n := range all {
			header += "#   " + n + "\n"
		}
	}
	b, err := encodeConfig(globals{}, jobs, header+"\n")
	return b, notes, err
}

// liftConfigSecrets moves credentials typed into the config's jobs into the secret store.
func liftConfigSecrets(path string) ([]string, error) {
	var names []string
	err := updateConfig(path, func(_ *globals, jobs []*Job) ([]*Job, error) {
		var err error
		names, err = liftSecrets(jobs, true)
		if len(names) == 0 && err == nil {
			return nil, errNothing
		}
		return jobs, err
	})
	if errors.Is(err, errNothing) {
		err = nil
	}
	return names, err
}

var errNothing = errors.New("nothing to change")
