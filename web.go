package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var indexHTML []byte

var tokenMu sync.Mutex

// webToken returns the web UI's access token, creating it on first use. The web server and the tailnet both ask
// at startup, so creation is locked here and exclusive on disk (another process may be starting too).
func webToken() (string, error) {
	tokenMu.Lock()
	defer tokenMu.Unlock()
	p := filepath.Join(stateDir(), "web-token")
	for range 40 {
		if b, err := os.ReadFile(p); err == nil && len(bytes.TrimSpace(b)) >= 32 {
			return string(bytes.TrimSpace(b)), nil
		}
		b := make([]byte, 24)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		t := hex.EncodeToString(b)
		if err := os.MkdirAll(stateDir(), 0o700); err != nil {
			return "", err
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, os.ErrExist) {
			// another process is writing it right now; only an old broken file gets replaced
			if fi, err := os.Stat(p); err == nil && time.Since(fi.ModTime()) > 5*time.Second {
				os.Remove(p)
			}
			time.Sleep(25 * time.Millisecond)
			continue
		}
		if err != nil {
			return "", err
		}
		_, err = f.WriteString(t + "\n")
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		return t, err
	}
	return "", errors.New("couldn't create the web token in " + p)
}

type jobView struct {
	Name      string    `json:"name"`
	Schedule  string    `json:"schedule"`
	Timezone  string    `json:"timezone,omitempty"`
	Target    string    `json:"target"`
	Command   string    `json:"command,omitempty"`
	Paused    string    `json:"paused,omitempty"` // reason
	Condition string    `json:"condition,omitempty"`
	Running   bool      `json:"running"`
	Next      time.Time `json:"next"`
	Last      *Run      `json:"last,omitempty"`
	Expect    string    `json:"expect,omitempty"`
	After     []string  `json:"after,omitempty"`
	Retries   int       `json:"retries,omitempty"`
	Secrets   []string  `json:"secrets,omitempty"`
}

var logFileRe = regexp.MustCompile(`^\d{8}-\d{6}\.\d{3}(-\d+)?\.log$`)

func webHandler(ctx context.Context, path, token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; connect-src 'self'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-cache") // after an upgrade, the browser must not keep showing the old dashboard
		w.Write(indexHTML)
	})

	// A custom Authorization header can't be sent cross-site without CORS, which we never allow, so this also stops CSRF.
	authOK := func(r *http.Request) bool {
		return subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) == 1
	}
	api := func(h func(r *http.Request) (any, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			if !authOK(r) {
				w.WriteHeader(http.StatusUnauthorized)
				json.NewEncoder(w).Encode(map[string]string{"error": "bad or missing token"})
				return
			}
			v, err := h(r)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				v = map[string]string{"error": err.Error()}
			}
			json.NewEncoder(w).Encode(v)
		}
	}

	mux.Handle("GET /api/jobs", api(func(r *http.Request) (any, error) {
		jobs, err := loadConfig(path)
		if err != nil {
			return nil, err
		}
		last, _ := lastRuns()
		paused := readPaused()
		now := time.Now()
		views := []jobView{}
		for _, j := range jobs {
			v := jobView{Name: j.Name, Schedule: j.scheduleText(), Timezone: j.Timezone, Target: j.displayTarget(),
				Command: j.Command, Paused: paused[j.Name], Running: isRunning(j.Name), Next: j.sched.Next(now)}
			if j.When != nil {
				v.Condition = j.When.describe()
			}
			if j.Expect != nil {
				v.Expect = j.Expect.describe()
			}
			v.After, v.Retries, v.Secrets = j.After, j.Retries, j.usesSecrets()
			if j.Paused {
				v.Paused = "config"
			}
			if r, ok := last[j.Name]; ok {
				r.Log = filepath.Base(r.Log)
				v.Last = &r
			}
			views = append(views, v)
		}
		return views, nil
	}))

	// GET /api/history?job=&limit=&before= returns runs newest first; before (a run's start) pages back.
	mux.Handle("GET /api/history", api(func(r *http.Request) (any, error) {
		runs, err := readRuns()
		q := r.URL.Query()
		job := q.Get("job")
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit <= 0 || limit > 500 {
			limit = 100
		}
		var before time.Time
		if b := q.Get("before"); b != "" {
			if before, err = time.Parse(time.RFC3339Nano, b); err != nil {
				return nil, errors.New("before must be a run's start time")
			}
		}
		out := []Run{}
		for i := len(runs) - 1; i >= 0 && len(out) < limit; i-- {
			if (job == "" || runs[i].Job == job) && (before.IsZero() || runs[i].Start.Before(before)) {
				runs[i].Log = filepath.Base(runs[i].Log) // never hand out full paths
				out = append(out, runs[i])
			}
		}
		return out, err
	}))

	mux.Handle("GET /api/jobs/{name}/stats", api(func(r *http.Request) (any, error) {
		j, err := findJobByName(path, r.PathValue("name"))
		if err != nil {
			return nil, err
		}
		runs, err := readRuns()
		st := computeStats(runs, j.Name, time.Now())
		var next []time.Time
		for t, i := time.Now(), 0; i < 5; i++ {
			if t = j.sched.Next(t); t.IsZero() {
				break
			}
			next = append(next, t)
		}
		return map[string]any{"stats": st, "next": next}, err
	}))

	mux.Handle("GET /api/history/usage", api(func(r *http.Request) (any, error) {
		days, mb := historyLimits(path)
		return map[string]any{"usage": historyStats(), "days": days, "mb": mb}, nil
	}))

	mux.Handle("POST /api/history/prune", api(func(r *http.Request) (any, error) {
		n, err := pruneHistory(historyLimits(path))
		return map[string]any{"removed": n, "usage": historyStats()}, err
	}))

	mux.Handle("GET /api/log", api(func(r *http.Request) (any, error) {
		job, file := r.URL.Query().Get("job"), r.URL.Query().Get("file")
		if !nameRe.MatchString(job) || !logFileRe.MatchString(file) {
			return nil, errors.New("bad job or file")
		}
		f, err := os.Open(filepath.Join(stateDir(), "logs", job, file))
		if err != nil {
			return nil, errors.New("log not found (only the last 50 are kept)")
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, 256<<10))
		return map[string]string{"text": string(b)}, err
	}))

	readJSON := func(r *http.Request, v any) error {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v); err != nil {
			return fmt.Errorf("bad request: %w", err)
		}
		return nil
	}

	mux.Handle("GET /api/jobs/{name}/config", api(func(r *http.Request) (any, error) {
		j, err := findJobByName(path, r.PathValue("name"))
		if err != nil {
			return nil, err
		}
		return inputOf(j), nil
	}))

	// PUT /api/jobs/{name} creates the job, or updates it (a different name in the body renames it).
	mux.Handle("PUT /api/jobs/{name}", api(func(r *http.Request) (any, error) {
		var in jobInput
		if err := readJSON(r, &in); err != nil {
			return nil, err
		}
		nj, err := in.job()
		if err != nil {
			return nil, err
		}
		lifted, err := liftSecrets([]*Job{nj}, true) // a token typed into a header goes to the secret store
		if err != nil {
			return nil, err
		}
		old := r.PathValue("name")
		err = updateConfig(path, func(_ *globals, jobs []*Job) ([]*Job, error) {
			for i, j := range jobs {
				if j.Name == old {
					nj.Paused = j.Paused
					jobs[i] = nj
					return jobs, nil
				}
			}
			return append(jobs, nj), nil
		})
		if err == nil && old != nj.Name {
			setPaused(old, "", false) // a rename leaves no stale pause behind
		}
		return map[string]any{"name": nj.Name, "secrets": lifted}, err
	}))

	mux.Handle("DELETE /api/jobs/{name}", api(func(r *http.Request) (any, error) {
		name := r.PathValue("name")
		err := updateConfig(path, func(_ *globals, jobs []*Job) ([]*Job, error) {
			for i, j := range jobs {
				if j.Name == name {
					return append(jobs[:i], jobs[i+1:]...), nil
				}
			}
			return nil, fmt.Errorf("no job named %q", name)
		})
		if err == nil {
			setPaused(name, "", false)
		}
		return map[string]bool{"ok": err == nil}, err
	}))

	// POST /api/schedule-preview returns the next runs for a schedule and rules, with the command each would run.
	mux.Handle("POST /api/schedule-preview", api(func(r *http.Request) (any, error) {
		var in jobInput
		if err := readJSON(r, &in); err != nil {
			return nil, err
		}
		j := &Job{Name: "preview", Schedule: strings.TrimSpace(in.Schedule), Timezone: strings.TrimSpace(in.Timezone),
			Rules: in.Rules, Command: orDefault(in.Command, "(the job's command)")}
		if err := j.validate(); err != nil {
			return nil, err
		}
		type next struct {
			Time    time.Time `json:"time"`
			Command string    `json:"command"`
		}
		out, t := []next{}, time.Now()
		for i := 0; i < 6; i++ {
			if t = j.sched.Next(t); t.IsZero() {
				break
			}
			out = append(out, next{t, j.commandAt(t)})
		}
		if len(out) == 0 {
			return nil, errors.New("this schedule never runs")
		}
		return out, nil
	}))

	// POST /api/check-test runs a job's check step once and reports what would happen, without running the job.
	mux.Handle("POST /api/check-test", api(func(r *http.Request) (any, error) {
		var in jobInput
		if err := readJSON(r, &in); err != nil {
			return nil, err
		}
		in.Name = orDefault(strings.TrimSpace(in.Name), "test")
		j, err := in.job()
		if err != nil {
			return nil, err
		}
		if j.When == nil {
			return nil, errors.New("add a check first")
		}
		sj, used, err := j.withSecrets()
		if err != nil {
			return nil, err
		}
		res, err := runCheck(r.Context(), sj)
		if res != nil && len(used) > 0 { // what the dashboard shows mustn't carry a secret
			var b strings.Builder
			redacting(&b, used).Write([]byte(res.Output))
			res.Output = b.String()
		}
		if err != nil {
			if res != nil { // ran, but the output couldn't be used: still show it
				return map[string]any{"error": err.Error(), "output": res.Output, "status": res.Status}, nil
			}
			return nil, err
		}
		if next := j.sched.Next(time.Now()); !next.IsZero() {
			j.Command = j.commandAt(next) // show what the next scheduled run would do, rule commands included
		}
		filled := j.withVars(res.Vars)
		wouldRun := filled.Command
		if kind, _ := j.kind(); kind == "http" {
			wouldRun = filled.Method + " " + filled.displayTarget()
		}
		return map[string]any{"result": res, "would_run": wouldRun}, nil
	}))

	// POST /api/import previews (preview: true) or adds crontab entries from pasted text, a URL or ssh://host.
	mux.Handle("POST /api/import", api(func(r *http.Request) (any, error) {
		var in struct {
			Text, Source, Target string
			Preview              bool
		}
		if err := readJSON(r, &in); err != nil {
			return nil, err
		}
		data := []byte(in.Text)
		target := strings.TrimSpace(in.Target)
		if src := strings.TrimSpace(in.Source); src != "" {
			if !isHTTP(src) && !strings.HasPrefix(src, "ssh://") {
				return nil, errors.New("source must be an http(s) URL or ssh://user@host")
			}
			var err error
			if data, _, err = readSource(src); err != nil {
				return nil, err
			}
			if target == "" && strings.HasPrefix(src, "ssh://") {
				target = src
			}
		}
		if target == "" {
			target = "local"
		}
		var out struct {
			Jobs     []jobInput `json:"jobs"`
			Warnings []string   `json:"warnings"`
		}
		err := updateConfig(path, func(_ *globals, jobs []*Job) ([]*Job, error) {
			taken := map[string]bool{}
			for _, j := range jobs {
				taken[j.Name] = true
			}
			parsed, warns := parseImport(data, target, taken)
			out.Warnings = warns
			for _, j := range parsed {
				out.Jobs = append(out.Jobs, inputOf(j))
			}
			switch {
			case len(parsed) == 0:
				return nil, errors.New("no jobs found: paste crontab lines or a cronhop jobs file ([[job]] blocks)")
			case in.Preview:
				return nil, errPreviewOnly
			}
			lifted, err := liftSecrets(parsed, true)
			if err != nil {
				return nil, err
			}
			for _, n := range lifted {
				out.Warnings = append(out.Warnings, "a credential in the file was saved as the secret "+n)
			}
			return append(jobs, parsed...), nil
		})
		if errors.Is(err, errPreviewOnly) {
			err = nil
		}
		return out, err
	}))

	mux.Handle("GET /api/settings", api(func(r *http.Request) (any, error) {
		g := readGlobals(path)
		days, mb := historyLimits(path)
		return map[string]any{"notify": g.Notify, "check_updates": g.updatesOn(), "auto_update": g.AutoUpdate, "history_days": days, "history_mb": mb,
			"status_page": g.StatusPage, "config": path, "version": version}, nil
	}))

	mux.Handle("PUT /api/settings", api(func(r *http.Request) (any, error) {
		var in struct {
			Notify       string
			CheckUpdates *bool `json:"check_updates"`
			AutoUpdate   *bool `json:"auto_update"`
			HistoryDays  *int  `json:"history_days"`
			HistoryMB    *int  `json:"history_mb"`
			StatusPage   *bool `json:"status_page"`
		}
		if err := readJSON(r, &in); err != nil {
			return nil, err
		}
		err := updateConfig(path, func(g *globals, jobs []*Job) ([]*Job, error) {
			g.Notify = strings.TrimSpace(in.Notify)
			for _, v := range []*int{in.HistoryDays, in.HistoryMB} {
				if v != nil && *v < 0 {
					return nil, errors.New("history limits must be 0 (no limit) or more")
				}
			}
			if in.HistoryDays != nil {
				g.HistoryDays = in.HistoryDays
			}
			if in.HistoryMB != nil {
				g.HistoryMB = in.HistoryMB
			}
			if in.StatusPage != nil {
				g.StatusPage = *in.StatusPage
			}
			if in.AutoUpdate != nil {
				g.AutoUpdate = *in.AutoUpdate
			}
			if in.CheckUpdates != nil {
				g.CheckUpdates = nil // on is the default, so it isn't written
				if !*in.CheckUpdates {
					g.CheckUpdates = in.CheckUpdates
				}
			}
			return jobs, nil
		})
		return map[string]bool{"ok": err == nil}, err
	}))

	mux.Handle("GET /api/update", api(func(r *http.Request) (any, error) { return readUpdateInfo(), nil }))
	mux.Handle("POST /api/update/check", api(func(r *http.Request) (any, error) { return checkUpdate(r.Context()), nil }))

	mux.Handle("POST /api/test-notify", api(func(r *http.Request) (any, error) {
		var in struct{ URL string }
		if err := readJSON(r, &in); err != nil {
			return nil, err
		}
		if !isHTTP(in.URL) {
			return nil, errors.New("enter an http(s) webhook URL")
		}
		msg := "cronhop: test alert, your webhook works"
		body, _ := json.Marshal(map[string]string{"text": msg, "content": msg, "job": "test", "status": "test"})
		return map[string]bool{"ok": true}, postJSON(in.URL, body)
	}))

	mux.Handle("POST /api/jobs/{name}/{action}", api(func(r *http.Request) (any, error) {
		j, err := findJobByName(path, r.PathValue("name"))
		if err != nil {
			return nil, err
		}
		switch r.PathValue("action") {
		case "run":
			if !startRun(ctx, j) {
				return nil, errors.New("already running")
			}
		case "pause":
			err = setPaused(j.Name, "manual", true)
		case "resume":
			err = resumeJob(path, j)
		default:
			return nil, errors.New("unknown action")
		}
		return map[string]bool{"ok": err == nil}, err
	}))
	extraRoutes(mux, path, api, readJSON, authOK)
	return mux
}

var errPreviewOnly = errors.New("preview only")

// webAnyPort lets the tray fall back to a free port when its default one is taken.
var webAnyPort bool

func webURLPath() string { return filepath.Join(stateDir(), "web.url") }

// dashboardURL returns the running dashboard's address with the token (and an optional view to open),
// or an error if no cronhop process is serving it.
func dashboardURL(view string) (string, error) {
	b, err := os.ReadFile(webURLPath())
	base := strings.TrimSpace(string(b))
	if err == nil {
		c := http.Client{Timeout: 2 * time.Second}
		var resp *http.Response
		if resp, err = c.Get(base + "/"); err == nil {
			resp.Body.Close()
		}
	}
	if err != nil {
		return "", errors.New("the dashboard isn't running. Start cronhop with `brew services start cronhop`, `cronhop tray`, or `cronhop daemon --web 127.0.0.1:8787`")
	}
	tok, err := webToken()
	if err != nil {
		return "", err
	}
	u := base + "/#token=" + tok
	if view != "" {
		u += "&view=" + view
	}
	return u, nil
}

func serveWeb(ctx context.Context, path, addr string) error {
	token, err := webToken()
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil && webAnyPort {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		return err
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	host, _, _ := net.SplitHostPort(addr)
	if host == "" || host == "0.0.0.0" || host == "::" || !isLoopback(host) && net.ParseIP(host) == nil {
		host = "127.0.0.1"
	}
	os.WriteFile(webURLPath(), []byte("http://"+net.JoinHostPort(host, port)+"\n"), 0o600) // for `cronhop open`
	if host, _, _ := net.SplitHostPort(addr); !isLoopback(host) {
		log.Printf("warning: web UI is plain HTTP on %s; put it behind HTTPS (reverse proxy) or use an SSH tunnel", addr)
	}
	log.Printf("web UI on http://%s (token: run `cronhop web-token`)", ln.Addr())
	srv := &http.Server{Handler: webHandler(ctx, path, token), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		srv.Shutdown(context.Background())
	}()
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("web UI: %w", err)
	}
	return nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
