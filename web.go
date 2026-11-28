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
	"strings"
	"time"
)

//go:embed web/index.html
var indexHTML []byte

// webToken returns the web UI's access token, creating it on first use.
func webToken() (string, error) {
	p := filepath.Join(stateDir(), "web-token")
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
	return t, os.WriteFile(p, []byte(t+"\n"), 0o600)
}

type jobView struct {
	Name     string    `json:"name"`
	Schedule string    `json:"schedule"`
	Timezone string    `json:"timezone,omitempty"`
	Target   string    `json:"target"`
	Command  string    `json:"command,omitempty"`
	Paused   string    `json:"paused,omitempty"` // reason
	Running  bool      `json:"running"`
	Next     time.Time `json:"next"`
	Last     *Run      `json:"last,omitempty"`
}

var logFileRe = regexp.MustCompile(`^\d{8}-\d{6}\.\d{3}\.log$`)

func webHandler(ctx context.Context, path, token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; connect-src 'self'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		w.Write(indexHTML)
	})

	// A custom Authorization header can't be sent cross-site without CORS, which we never allow, so this also stops CSRF.
	api := func(h func(r *http.Request) (any, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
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
			v := jobView{Name: j.Name, Schedule: j.Schedule, Timezone: j.Timezone, Target: j.displayTarget(),
				Command: j.Command, Paused: paused[j.Name], Running: isRunning(j.Name), Next: j.sched.Next(now)}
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

	mux.Handle("GET /api/history", api(func(r *http.Request) (any, error) {
		runs, err := readRuns()
		job := r.URL.Query().Get("job")
		out := []Run{}
		for i := len(runs) - 1; i >= 0 && len(out) < 100; i-- {
			if job == "" || runs[i].Job == job {
				runs[i].Log = filepath.Base(runs[i].Log) // never hand out full paths
				out = append(out, runs[i])
			}
		}
		return out, err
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
			err = setPaused(j.Name, "", false)
		default:
			return nil, errors.New("unknown action")
		}
		return map[string]bool{"ok": err == nil}, err
	}))
	return mux
}

func serveWeb(ctx context.Context, path, addr string) error {
	token, err := webToken()
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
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
