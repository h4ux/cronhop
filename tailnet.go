package main

import (
	"context"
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
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tsnet"
)

// The tailnet lets the cronhops on all your machines see each other, with no ports opened: each joins your
// Tailscale network as its own device (cronhop-<host>), serves its API there, and the dashboard on any of
// them can show and manage the others. Who may connect is decided by Tailscale identity, not a token.

type tailnetInfo struct {
	Enabled bool      `json:"enabled"`
	State   string    `json:"state"` // off, starting, needs-login, running, error
	AuthURL string    `json:"auth_url,omitempty"`
	Name    string    `json:"name"`
	DNS     string    `json:"dns,omitempty"`
	IP      string    `json:"ip,omitempty"`
	Error   string    `json:"error,omitempty"`
	Updated time.Time `json:"updated"`
}

var tn struct {
	sync.Mutex
	srv  *tsnet.Server
	name string
	info tailnetInfo
}

func tailnetDir() string      { return filepath.Join(stateDir(), "tailnet") }
func tailnetInfoPath() string { return filepath.Join(stateDir(), "tailnet.json") }
func tailnetNodeName(g globals) string {
	if g.TailnetName != "" {
		return g.TailnetName
	}
	h, _ := os.Hostname()
	h = strings.ToLower(strings.Split(h, ".")[0])
	h = strings.Trim(regexp.MustCompile(`[^a-z0-9-]+`).ReplaceAllString(h, "-"), "-")
	if h == "" {
		h = "host"
	}
	return "cronhop-" + h
}

// readTailnetInfo is the node's state as last written by the process running it (for the CLI and UI-only processes).
func readTailnetInfo() tailnetInfo {
	var i tailnetInfo
	if b, err := os.ReadFile(tailnetInfoPath()); err == nil {
		json.Unmarshal(b, &i)
	}
	return i
}

func setTailnetInfo(i tailnetInfo) {
	i.Updated = time.Now()
	tn.info = i
	b, _ := json.MarshalIndent(i, "", "  ")
	os.WriteFile(tailnetInfoPath(), b, 0o600)
}

// tailnetLoop starts and stops this machine's tailnet node as the config's tailnet setting changes.
func tailnetLoop(ctx context.Context, path string) {
	token, err := webToken()
	if err != nil {
		log.Printf("tailnet: %v", err)
		return
	}
	handler := webHandler(ctx, path, token)
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	defer stopTailnet(false)
	for {
		g := readGlobals(path)
		name := tailnetNodeName(g)
		tn.Lock()
		running := tn.srv != nil
		if running && (!g.Tailnet || tn.name != name) {
			tn.Unlock()
			stopTailnet(false)
			tn.Lock()
			running = false
		}
		if g.Tailnet && !running {
			startTailnet(ctx, name, handler, token)
		}
		if tn.srv != nil {
			refreshTailnetInfo(ctx)
		} else if !g.Tailnet && tn.info.State != "off" {
			setTailnetInfo(tailnetInfo{State: "off", Name: name})
		}
		tn.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// startTailnet runs with tn locked.
func startTailnet(ctx context.Context, name string, handler http.Handler, token string) {
	key, _ := getSecret("TS_AUTHKEY") // optional: without it, the dashboard shows a sign-in link
	srv := &tsnet.Server{Dir: tailnetDir(), Hostname: name, AuthKey: key, Logf: func(string, ...any) {}}
	ln, err := srv.Listen("tcp", ":80")
	if err != nil {
		srv.Close()
		setTailnetInfo(tailnetInfo{Enabled: true, State: "error", Name: name, Error: err.Error()})
		log.Printf("tailnet: %v", err)
		return
	}
	tn.srv, tn.name = srv, name
	setTailnetInfo(tailnetInfo{Enabled: true, State: "starting", Name: name})
	hs := &http.Server{Handler: tailnetGuard(srv, handler, token), ReadHeaderTimeout: 10 * time.Second}
	go hs.Serve(ln)
	log.Printf("tailnet: joining as %s", name)
}

func stopTailnet(logout bool) {
	tn.Lock()
	defer tn.Unlock()
	if tn.srv == nil {
		return
	}
	if logout {
		if lc, err := tn.srv.LocalClient(); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			lc.Logout(ctx)
			cancel()
		}
	}
	tn.srv.Close()
	tn.srv = nil
	if logout {
		os.RemoveAll(tailnetDir())
	}
	setTailnetInfo(tailnetInfo{State: "off", Name: tn.name})
}

// refreshTailnetInfo runs with tn locked.
func refreshTailnetInfo(ctx context.Context) {
	lc, err := tn.srv.LocalClient()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	st, err := lc.StatusWithoutPeers(ctx)
	i := tailnetInfo{Enabled: true, Name: tn.name, State: "starting"}
	switch {
	case err != nil:
		i.State, i.Error = "error", err.Error()
	case st.BackendState == "Running":
		i.State = "running"
		if st.Self != nil {
			i.DNS = strings.TrimSuffix(st.Self.DNSName, ".")
			if len(st.Self.TailscaleIPs) > 0 {
				i.IP = st.Self.TailscaleIPs[0].String()
			}
		}
	case st.AuthURL != "" || st.BackendState == "NeedsLogin":
		i.State, i.AuthURL = "needs-login", st.AuthURL
	}
	if i != tn.info || time.Since(tn.info.Updated) > time.Minute {
		setTailnetInfo(i)
	}
}

// tailnetGuard admits only allowed Tailscale identities, and treats them as signed in to the API.
func tailnetGuard(srv *tsnet.Server, next http.Handler, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deny := func(code int, msg string) { http.Error(w, msg, code) }
		lc, err := srv.LocalClient()
		if err != nil {
			deny(http.StatusServiceUnavailable, "tailnet not ready")
			return
		}
		st, err := lc.StatusWithoutPeers(r.Context())
		if err != nil || st.Self == nil {
			deny(http.StatusServiceUnavailable, "tailnet not ready")
			return
		}
		// The Host must be this node's own name or address: that stops DNS rebinding from a web page
		// open on one of your devices.
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		dns := strings.TrimSuffix(st.Self.DNSName, ".")
		ok := strings.EqualFold(host, dns) || strings.EqualFold(host, strings.Split(dns, ".")[0])
		for _, ip := range st.Self.TailscaleIPs {
			ok = ok || strings.Trim(host, "[]") == ip.String()
		}
		if !ok {
			deny(http.StatusMisdirectedRequest, "wrong host")
			return
		}
		who, err := lc.WhoIs(r.Context(), r.RemoteAddr)
		if err != nil {
			deny(http.StatusForbidden, "unknown tailnet peer")
			return
		}
		self := st.User[st.Self.UserID].LoginName
		if !tailnetAllowed(who, self, readGlobals(configPath()).TailnetAllow, st.Self.Tags != nil && st.Self.Tags.Len() > 0) {
			deny(http.StatusForbidden, "this cronhop belongs to someone else; its owner can add you to tailnet_allow")
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			// Browsers send custom headers cross-site only after a CORS check we never pass, so requiring one stops
			// other web pages from posting here. The dashboard always sends Authorization; peers send X-Cronhop.
			if r.Header.Get("Authorization") == "" && r.Header.Get("X-Cronhop") == "" {
				deny(http.StatusForbidden, "missing header")
				return
			}
			if strings.HasPrefix(r.URL.Path, "/api/peers") || strings.HasPrefix(r.URL.Path, "/api/tailnet") {
				deny(http.StatusForbidden, "manage the tailnet on the machine itself")
				return
			}
			r.Header.Set("Authorization", "Bearer "+token)
		}
		next.ServeHTTP(w, r)
	})
}

// tailnetAllowed: the node's owner (when the node isn't tagged), plus anyone or any tag listed in tailnet_allow.
func tailnetAllowed(who *apitype.WhoIsResponse, selfLogin string, allow []string, selfTagged bool) bool {
	if who == nil || who.Node == nil || who.UserProfile == nil {
		return false
	}
	tagged := who.Node.IsTagged()
	if !tagged && !selfTagged && who.UserProfile.LoginName != "" && who.UserProfile.LoginName == selfLogin {
		return true
	}
	for _, a := range allow {
		if a == who.UserProfile.LoginName && !tagged || strings.HasPrefix(a, "tag:") && slices.Contains(who.Node.Tags, a) {
			return true
		}
	}
	return false
}

type peerInfo struct {
	Name   string    `json:"name"` // short MagicDNS name, used in /api/peers/{name}/...
	DNS    string    `json:"dns"`
	OS     string    `json:"os"`
	Online bool      `json:"online"`
	Seen   time.Time `json:"last_seen,omitzero"`
}

func errNoTailnet() error {
	if readGlobals(configPath()).Tailnet {
		return errors.New("the tailnet runs in the cronhop process that schedules jobs; it isn't this one")
	}
	return errors.New("turn on the tailnet in Settings first")
}

// tailnetPeers lists the other cronhops on the tailnet.
func tailnetPeers(ctx context.Context) ([]peerInfo, error) {
	tn.Lock()
	srv := tn.srv
	tn.Unlock()
	if srv == nil {
		return nil, errNoTailnet()
	}
	lc, err := srv.LocalClient()
	if err != nil {
		return nil, err
	}
	st, err := lc.Status(ctx)
	if err != nil {
		return nil, err
	}
	out := []peerInfo{}
	for _, p := range st.Peer {
		dns := strings.TrimSuffix(p.DNSName, ".")
		short := strings.Split(dns, ".")[0]
		if !strings.HasPrefix(short, "cronhop-") {
			continue
		}
		out = append(out, peerInfo{Name: short, DNS: dns, OS: p.OS, Online: p.Online, Seen: p.LastSeen})
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Name < out[k].Name })
	return out, nil
}

// proxyPeer forwards a dashboard API call to another machine's cronhop over the tailnet.
func proxyPeer(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]string{"error": msg})
	}
	peers, err := tailnetPeers(r.Context())
	if err != nil {
		fail(http.StatusBadRequest, err.Error())
		return
	}
	var dns string
	for _, p := range peers { // only known cronhop peers, never an arbitrary address
		if p.Name == r.PathValue("peer") {
			dns = p.DNS
		}
	}
	if dns == "" {
		fail(http.StatusNotFound, "no cronhop called "+r.PathValue("peer")+" on your tailnet")
		return
	}
	tn.Lock()
	srv := tn.srv
	tn.Unlock()
	u := "http://" + dns + "/api/" + r.PathValue("rest")
	if r.URL.RawQuery != "" {
		u += "?" + r.URL.RawQuery
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.Method, u, io.LimitReader(r.Body, 1<<20))
	if err != nil {
		fail(http.StatusBadRequest, err.Error())
		return
	}
	req.Header.Set("Content-Type", r.Header.Get("Content-Type"))
	req.Header.Set("X-Cronhop", "peer")
	resp, err := srv.HTTPClient().Do(req)
	if err != nil {
		fail(http.StatusBadGateway, fmt.Sprintf("%s didn't answer: %v", r.PathValue("peer"), err))
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden && !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		fail(http.StatusForbidden, r.PathValue("peer")+": "+strings.TrimSpace(string(b)))
		return
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, io.LimitReader(resp.Body, 8<<20))
}
