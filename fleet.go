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
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tailscale/tailcat"
	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
	"tailscale.com/types/logger"
)

// The fleet: one cronhop, the controller, shows and manages the jobs of every machine. A member is reached over
// Tailscale when the machine runs it (the controller finds your devices by itself), and otherwise over tailcat
// (Tailscale's encrypted data plane without an account or control server): the member serves a private address,
// you paste it into the controller once, and from then on only that controller is let in.

// defaultFleetPort is where machines on Tailscale serve the fleet API (members) or answer "who are you"
// (controllers), on their Tailscale addresses only. fleet_port changes it; every machine in a fleet uses the same.
var defaultFleetPort = "8786"

func fleetPort() string {
	if p := readGlobals(configPath()).FleetPort; p > 0 {
		return strconv.Itoa(p)
	}
	return defaultFleetPort
}

// listenErr explains a port that's already taken.
func listenErr(err error) error {
	if errors.Is(err, syscall.EADDRINUSE) {
		return fmt.Errorf("port %s is already in use on this machine; pick another for the whole fleet with `cronhop fleet port <number>` (or Settings → Fleet)", fleetPort())
	}
	return err
}

type fleetInfo struct {
	Role    string    `json:"role"`              // "", controller, member
	Via     string    `json:"via,omitempty"`     // tailscale or tailcat (members)
	State   string    `json:"state"`             // off, starting, ready, error
	Name    string    `json:"name,omitempty"`    // on Tailscale: this device's name
	Address string    `json:"address,omitempty"` // on tailcat: the address to paste into the controller
	Paired  bool      `json:"paired,omitempty"`  // on tailcat: a controller has claimed this machine
	Error   string    `json:"error,omitempty"`
	Updated time.Time `json:"updated"`
}

func (g globals) fleetRole() string {
	if g.Fleet == "" && g.Tailnet { // v0.8 configs
		return "member"
	}
	return g.Fleet
}

func fleetDir() string      { return filepath.Join(stateDir(), "fleet") }
func fleetInfoPath() string { return filepath.Join(fleetDir(), "info.json") }
func readJSONFile(p string, v any) error {
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
func writeJSONFile(p string, v any) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	if err := os.WriteFile(p+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

func readFleetInfo() fleetInfo {
	var i fleetInfo
	readJSONFile(fleetInfoPath(), &i)
	return i
}

func shortHostname() string {
	h, _ := os.Hostname()
	h = strings.ToLower(strings.Split(h, ".")[0])
	h = strings.Trim(regexp.MustCompile(`[^a-z0-9-]+`).ReplaceAllString(h, "-"), "-")
	return orDefault(h, "host")
}

// --- Tailscale, when the machine runs it ---

var tsLocal local.Client

// whoIs asks Tailscale who is at a tailnet address (a var for tests).
var whoIs = func(ctx context.Context, addr string) (*apitype.WhoIsResponse, error) {
	return tsLocal.WhoIs(ctx, addr)
}

// tailscaleStatus is the machine's Tailscale state, or nil when Tailscale isn't installed, running and signed in.
var tailscaleStatus = func(ctx context.Context, peers bool) *ipnstate.Status {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	get := tsLocal.StatusWithoutPeers
	if peers {
		get = tsLocal.Status
	}
	st, err := get(ctx)
	if err != nil || st.BackendState != "Running" || st.Self == nil || len(st.Self.TailscaleIPs) == 0 {
		return nil
	}
	return st
}

// --- members ---

// memberKey is a tailcat member's identity. Its address stays the same across restarts because the key, the
// pre-shared key and the relay region are kept. The address is a secret until a controller claims the machine.
type memberKey struct {
	Key        key.NodePrivate      `json:"key"`
	PSK        tailcat.PresharedKey `json:"psk"`
	Region     *tailcfg.DERPRegion  `json:"region,omitempty"`
	Controller key.NodePublic       `json:"controller,omitzero"` // the only client let in, once claimed
}

var memberMu sync.Mutex

func memberKeyPath() string { return filepath.Join(fleetDir(), "member.json") }

func loadMemberKey() (memberKey, error) {
	memberMu.Lock()
	defer memberMu.Unlock()
	var mk memberKey
	if err := readJSONFile(memberKeyPath(), &mk); err == nil && !mk.Key.IsZero() {
		return mk, nil
	}
	mk = memberKey{Key: key.NewNode(), PSK: tailcat.NewPresharedKey()}
	return mk, writeJSONFile(memberKeyPath(), mk)
}

func updateMemberKey(f func(*memberKey)) error {
	mk, err := loadMemberKey()
	if err != nil {
		return err
	}
	memberMu.Lock()
	defer memberMu.Unlock()
	f(&mk)
	return writeJSONFile(memberKeyPath(), mk)
}

var fl struct {
	sync.Mutex
	via  string          // what this machine is served over now: "", tailscale, tailcat
	key  key.NodePrivate // the tailcat key it's served with
	ips  string          // the Tailscale addresses it's served on
	stop func()
	info fleetInfo
}

// fleetLoop runs in the scheduling process: it serves this machine to the fleet while it's a member, over
// Tailscale when that's up and over tailcat otherwise, and follows config and network changes.
func fleetLoop(ctx context.Context, path string) {
	token, err := webToken()
	if err != nil {
		log.Printf("fleet: %v", err)
		return
	}
	handler := webHandler(ctx, path, token)
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	defer fleetStop()
	for {
		fleetStep(ctx, readGlobals(path).fleetRole(), handler, token)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func fleetStep(ctx context.Context, role string, handler http.Handler, token string) {
	i := fleetInfo{Role: role, State: "off"}
	var st *ipnstate.Status
	if role != "" && os.Getenv("CRONHOP_FLEET_VIA") != "tailcat" { // for a controller that isn't on Tailscale
		st = tailscaleStatus(ctx, false)
	}
	if st != nil {
		i.Name = strings.TrimSuffix(st.Self.DNSName, ".")
	}
	switch role {
	case "controller":
		i.State = "ready"
		if st == nil {
			fleetStop()
			break
		}
		i.Via = "tailscale"
		// Answer "who are you" on Tailscale, so `cronhop fleet join` on a new machine can find this controller.
		ips := fmt.Sprint(st.Self.TailscaleIPs) + ":" + fleetPort()
		fl.Lock()
		same := fl.via == "controller" && fl.ips == ips
		fl.Unlock()
		if !same {
			fleetStop()
			if stop, err := serveControllerHello(st); err == nil {
				fl.Lock()
				fl.via, fl.ips, fl.stop = "controller", ips, stop
				fl.Unlock()
			} else {
				i.Error = "new machines can't find this controller: " + err.Error()
			}
		}
	case "member":
		if st != nil {
			ips := fmt.Sprint(st.Self.TailscaleIPs) + ":" + fleetPort()
			fl.Lock()
			same := fl.via == "tailscale" && fl.ips == ips
			fl.Unlock()
			i.Via, i.State = "tailscale", "ready"
			if !same {
				fleetStop()
				stop, err := serveTailscaleMember(st, handler, token)
				if err != nil {
					i.State, i.Error = "error", err.Error()
					break
				}
				fl.Lock()
				fl.via, fl.ips, fl.stop = "tailscale", ips, stop
				fl.Unlock()
				log.Printf("fleet: serving this machine on Tailscale as %s", i.Name)
			}
			break
		}
		i.Name = ""
		mk, err := loadMemberKey()
		if err != nil {
			i.State, i.Error = "error", err.Error()
			break
		}
		fl.Lock()
		same := fl.via == "tailcat" && fl.key.Equal(mk.Key)
		addr := fl.info.Address
		fl.Unlock()
		if !same {
			fleetStop()
			i.State = "starting"
			setFleetInfo(i)
			stop, a, err := serveTailcatMember(ctx, mk, handler, token)
			if err != nil {
				i.State, i.Error = "error", "can't reach the tailcat relay: "+err.Error()
				break
			}
			fl.Lock()
			fl.via, fl.key, fl.stop = "tailcat", mk.Key, stop
			fl.Unlock()
			addr = a
			log.Printf("fleet: serving this machine over tailcat")
		}
		i.Via, i.State, i.Address, i.Paired = "tailcat", "ready", addr, !mk.Controller.IsZero()
	default:
		fleetStop()
	}
	setFleetInfo(i)
}

func setFleetInfo(i fleetInfo) {
	fl.Lock()
	defer fl.Unlock()
	old := fl.info
	old.Updated = i.Updated
	if old == i && time.Since(fl.info.Updated) < time.Minute {
		return
	}
	i.Updated = time.Now()
	fl.info = i
	writeJSONFile(fleetInfoPath(), i)
}

func fleetStop() {
	fl.Lock()
	defer fl.Unlock()
	if fl.stop != nil {
		fl.stop()
	}
	fl.via, fl.key, fl.ips, fl.stop = "", key.NodePrivate{}, "", nil
}

// serveControllerHello serves only GET /api/fleet/hello (name, role, version) on the Tailscale addresses: nothing
// that needs a token, and only devices on your tailnet can reach it.
func serveControllerHello(st *ipnstate.Status) (func(), error) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/fleet/hello", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(fleetHello())
	})
	hs := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	n := 0
	var errs []error
	for _, ip := range st.Self.TailscaleIPs {
		ln, err := net.Listen("tcp", net.JoinHostPort(ip.String(), fleetPort()))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		n++
		go hs.Serve(ln)
	}
	if n == 0 {
		return nil, listenErr(errors.Join(errs...))
	}
	return func() { hs.Close() }, nil
}

func serveTailscaleMember(st *ipnstate.Status, handler http.Handler, token string) (func(), error) {
	hs := &http.Server{Handler: tailscaleGuard(handler, token), ReadHeaderTimeout: 10 * time.Second}
	var errs []error
	n := 0
	for _, ip := range st.Self.TailscaleIPs {
		ln, err := net.Listen("tcp", net.JoinHostPort(ip.String(), fleetPort()))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		n++
		go hs.Serve(ln)
	}
	if n == 0 {
		return nil, listenErr(errors.Join(errs...))
	}
	return func() { hs.Close() }, nil
}

func serveTailcatMember(ctx context.Context, mk memberKey, handler http.Handler, token string) (func(), string, error) {
	s := &tailcat.Server{Key: mk.Key, PresharedKey: mk.PSK, Region: mk.Region, Logf: logger.Discard,
		AllowClient: func(k key.NodePublic) bool {
			cur, err := loadMemberKey()
			return err == nil && (cur.Controller.IsZero() || cur.Controller == k)
		}}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ln, err := s.Listen(ctx, "tcp", ":80")
	if err != nil {
		s.Close()
		return nil, "", err
	}
	addr := s.TailcatAddr()
	if mk.Region == nil { // keep the relay region, so the address stays the same after a restart
		if ci, err := tailcat.ParseAddr(addr); err == nil && len(ci.Region) > 0 {
			updateMemberKey(func(m *memberKey) { m.Region = ci.Region[0] })
		}
	}
	hs := &http.Server{Handler: tailcatGuard(s, handler, token), ReadHeaderTimeout: 10 * time.Second}
	go hs.Serve(ln)
	return func() { hs.Close(); s.Close() }, string(addr), nil
}

// fleetBlocked: the fleet's own settings are managed on each machine, never through another one.
func fleetBlocked(path string) bool {
	return strings.HasPrefix(path, "/api/peers") || strings.HasPrefix(path, "/api/fleet") && path != "/api/fleet/hello" ||
		strings.HasPrefix(path, "/api/secrets/") && strings.HasSuffix(path, "/value") // values stay on their machine
}

// fleetPass hands an admitted fleet request to the dashboard's API, signed in.
func fleetPass(w http.ResponseWriter, r *http.Request, next http.Handler, token string) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		// Browsers send custom headers cross-site only after a CORS check we never pass, so requiring one stops
		// other web pages from posting here. The dashboard always sends Authorization; the controller X-Cronhop.
		if r.Header.Get("Authorization") == "" && r.Header.Get("X-Cronhop") == "" {
			http.Error(w, "missing header", http.StatusForbidden)
			return
		}
		if fleetBlocked(r.URL.Path) {
			http.Error(w, "manage the fleet on the machine itself", http.StatusForbidden)
			return
		}
		r.Header.Set("Authorization", "Bearer "+token)
	}
	next.ServeHTTP(w, r)
}

// tailscaleGuard admits your own Tailscale devices (and tailnet_allow), by Tailscale identity.
func tailscaleGuard(next http.Handler, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := tailscaleStatus(r.Context(), false)
		if st == nil {
			http.Error(w, "Tailscale isn't running", http.StatusServiceUnavailable)
			return
		}
		// The Host must be this device's own name or address: that stops DNS rebinding from a web page.
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.Trim(host, "[]")
		dns := strings.TrimSuffix(st.Self.DNSName, ".")
		ok := dns != "" && (strings.EqualFold(host, dns) || strings.EqualFold(host, strings.Split(dns, ".")[0]))
		for _, ip := range st.Self.TailscaleIPs {
			ok = ok || host == ip.String()
		}
		if !ok {
			http.Error(w, "wrong host", http.StatusMisdirectedRequest)
			return
		}
		who, err := tsLocal.WhoIs(r.Context(), r.RemoteAddr)
		if err != nil {
			http.Error(w, "unknown Tailscale device", http.StatusForbidden)
			return
		}
		self := st.User[st.Self.UserID].LoginName
		if !tailnetAllowed(who, self, readGlobals(configPath()).TailnetAllow, st.Self.Tags != nil && st.Self.Tags.Len() > 0) {
			if r.Header.Get("X-Cronhop") == "controller" {
				recordKnock(who) // so `cronhop fleet join` here can offer to let it in
			}
			http.Error(w, "not allowed in; to let it in, run on this machine: cronhop fleet allow "+allowName(who), http.StatusForbidden)
			return
		}
		fleetPass(w, r, next, token)
	})
}

// controllerTag is the Tailscale tag we suggest giving the controller, so members allow just that tag.
const controllerTag = "tag:cronhop"

// allowName is what to put in tailnet_allow to let this caller in: tag:cronhop if it has it, else its first tag,
// or its login.
func allowName(who *apitype.WhoIsResponse) string {
	if who.Node != nil && len(who.Node.Tags) > 0 {
		if slices.Contains(who.Node.Tags, controllerTag) {
			return controllerTag
		}
		return who.Node.Tags[0]
	}
	if who.UserProfile != nil && who.UserProfile.LoginName != "" {
		return who.UserProfile.LoginName
	}
	return "<login or tag:name>"
}

// tailnetAllowed: the device's owner (when the device isn't tagged), plus anyone or any tag listed in tailnet_allow.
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

// tailcatGuard admits only the controller this machine is paired with. The first client to claim it (it must know
// the secret address) becomes that controller.
func tailcatGuard(s *tailcat.Server, next http.Handler, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ap, err := netip.ParseAddrPort(r.RemoteAddr)
		var k key.NodePublic
		ok := err == nil
		if ok {
			k, ok = s.PeerKey(net.TCPAddrFromAddrPort(ap))
		}
		if !ok {
			http.Error(w, "unknown peer", http.StatusForbidden)
			return
		}
		if code, msg := claimMember(k, r.Method == http.MethodPost && r.URL.Path == "/api/fleet/claim"); code != 0 {
			if code == http.StatusOK {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]string{"name": shortHostname()})
				return
			}
			http.Error(w, msg, code)
			return
		}
		fleetPass(w, r, next, token)
	})
}

// claimMember decides a tailcat request from key k: 0 to let it through, or a status to answer with.
func claimMember(k key.NodePublic, claim bool) (int, string) {
	var cur key.NodePublic
	err := updateMemberKey(func(m *memberKey) {
		if claim && m.Controller.IsZero() {
			m.Controller = k
		}
		cur = m.Controller
	})
	switch {
	case err != nil:
		return http.StatusInternalServerError, err.Error()
	case cur != k:
		return http.StatusForbidden, "this machine is paired with another controller (run `cronhop fleet reset` on it to pair it again)"
	case claim:
		return http.StatusOK, ""
	}
	return 0, ""
}

// --- the controller ---

type fleetMachine struct {
	Name    string `json:"name"`
	Address string `json:"address"` // tailcat address: a secret
}

type controllerState struct {
	Key      key.NodePrivate `json:"key"` // this controller's identity, the one members pin
	Machines []fleetMachine  `json:"machines"`
}

var controllerMu sync.Mutex

func controllerPath() string { return filepath.Join(fleetDir(), "controller.json") }

func loadController() (controllerState, error) {
	controllerMu.Lock()
	defer controllerMu.Unlock()
	var cs controllerState
	if err := readJSONFile(controllerPath(), &cs); err == nil && !cs.Key.IsZero() {
		return cs, nil
	}
	cs = controllerState{Key: key.NewNode()}
	return cs, writeJSONFile(controllerPath(), cs)
}

func saveController(cs controllerState) error {
	controllerMu.Lock()
	defer controllerMu.Unlock()
	return writeJSONFile(controllerPath(), cs)
}

type tcConn struct {
	cl *tailcat.Client
	hc *http.Client
}

var tcConns = struct {
	sync.Mutex
	m map[string]tcConn
}{m: map[string]tcConn{}}

// tailcatHTTP is an HTTP client whose every connection goes to the member at addr, as this controller.
func tailcatHTTP(addr string, k key.NodePrivate) *http.Client {
	tcConns.Lock()
	defer tcConns.Unlock()
	id := addr + " " + k.Public().String()
	if c, ok := tcConns.m[id]; ok {
		return c.hc
	}
	cl := &tailcat.Client{Server: tailcat.Addr(addr), Key: k, Logf: logger.Discard}
	hc := &http.Client{Transport: &http.Transport{
		DialContext:     func(ctx context.Context, _, _ string) (net.Conn, error) { return cl.DialTCPPort(ctx, 80) },
		IdleConnTimeout: time.Minute,
	}}
	tcConns.m[id] = tcConn{cl, hc}
	return hc
}

func dropTailcat(addr string) {
	tcConns.Lock()
	defer tcConns.Unlock()
	for id, c := range tcConns.m {
		if strings.HasPrefix(id, addr+" ") {
			c.hc.CloseIdleConnections()
			c.cl.Close()
			delete(tcConns.m, id)
		}
	}
}

type peerInfo struct {
	Name   string    `json:"name"`
	Via    string    `json:"via"`
	Where  string    `json:"where,omitempty"` // Tailscale name, for display
	OS     string    `json:"os,omitempty"`
	Online bool      `json:"online"`
	Seen   time.Time `json:"last_seen,omitzero"`
	Error  string    `json:"error,omitempty"` // e.g. it runs cronhop but doesn't let this controller in
	base   string
	hc     *http.Client
}

type helloInfo struct {
	Name    string `json:"name"`
	OS      string `json:"os"`
	Version string `json:"version"`
	Role    string `json:"role,omitempty"`
}

// fleetACL is the Tailscale policy we suggest: a tag for the controller, and port 8786 open between it and the
// members, both ways (the controller manages members; members find the controller).
func fleetACL(memberTag, port string) string {
	return `// In the Tailscale admin console: Access controls. Merge these into your policy file.
"tagOwners": {
  "` + controllerTag + `": ["autogroup:admin"],
},
"acls": [
  // the cronhop controller manages the members
  {"action": "accept", "src": ["` + controllerTag + `"], "dst": ["` + memberTag + `:` + port + `"]},
  // members find the controller
  {"action": "accept", "src": ["` + memberTag + `"], "dst": ["` + controllerTag + `:` + port + `"]},
],
// Then give the controller machine the tag (Machines → … → Edit ACL tags → add ` + controllerTag + `),
// and on each member run: cronhop fleet allow ` + controllerTag
}

func fleetHello() helloInfo {
	return helloInfo{shortHostname(), runtime.GOOS, version, readGlobals(configPath()).fleetRole()}
}

// foundController is a controller on the tailnet, as seen from this machine.
type foundController struct {
	Name    string `json:"name"`    // its Tailscale name
	Allow   string `json:"allow"`   // what to put in tailnet_allow to let it in
	Allowed bool   `json:"allowed"` // it can already manage this machine
}

// findControllers asks the online devices on this tailnet whether they're a cronhop controller.
func findControllers(ctx context.Context, allow []string) ([]foundController, error) {
	st := tailscaleStatus(ctx, true)
	if st == nil {
		return nil, errors.New("Tailscale isn't running here")
	}
	self := st.User[st.Self.UserID].LoginName
	selfTagged := st.Self.Tags != nil && st.Self.Tags.Len() > 0
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	hc := &http.Client{Timeout: 3 * time.Second}
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out []foundController
	)
	for _, p := range st.Peer {
		if !p.Online || len(p.TailscaleIPs) == 0 {
			continue
		}
		ip := p.TailscaleIPs[0].String()
		name := strings.Split(strings.TrimSuffix(p.DNSName, "."), ".")[0]
		wg.Add(1)
		go func() {
			defer wg.Done()
			var h helloInfo
			if fleetCall(ctx, hc, "GET", "http://"+net.JoinHostPort(ip, fleetPort())+"/api/fleet/hello", &h) != nil || h.Role != "controller" {
				return
			}
			who, err := whoIs(ctx, ip)
			if err != nil {
				return
			}
			mu.Lock()
			out = append(out, foundController{name, allowName(who), tailnetAllowed(who, self, allow, selfTagged)})
			mu.Unlock()
		}()
	}
	wg.Wait()
	sort.Slice(out, func(i, k int) bool { return out[i].Name < out[k].Name })
	return out, nil
}

func fleetCall(ctx context.Context, hc *http.Client, method, u string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Cronhop", "controller")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode == http.StatusForbidden {
		return &fleetRefusal{strings.TrimSpace(string(b))}
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s", strings.TrimSpace(string(b)))
	}
	return json.Unmarshal(b, out)
}

// The machine list is cached briefly: finding cronhops on Tailscale means asking each online device.
var peerCache struct {
	sync.Mutex
	at    time.Time
	list  []peerInfo
	probe map[string]probeResult // Tailscale IP -> last answer
}

type probeResult struct {
	at      time.Time
	hello   *helloInfo
	refused string // it runs cronhop but turned us away, and why
}

// fleetRefusal: a machine answered but won't let this controller in.
type fleetRefusal struct{ msg string }

func (e *fleetRefusal) Error() string { return e.msg }

func errNotController() error {
	return errors.New("this machine isn't the fleet's controller; make it one in Settings → Fleet")
}

// fleetPeers lists the fleet's machines, as seen from this controller.
func fleetPeers(ctx context.Context) ([]peerInfo, error) {
	if readGlobals(configPath()).fleetRole() != "controller" {
		return nil, errNotController()
	}
	peerCache.Lock()
	defer peerCache.Unlock()
	if time.Since(peerCache.at) < 15*time.Second {
		return peerCache.list, nil
	}
	cs, err := loadController()
	if err != nil {
		return nil, err
	}
	if peerCache.probe == nil {
		peerCache.probe = map[string]probeResult{}
	}
	var (
		mu  sync.Mutex
		out = []peerInfo{}
		wg  sync.WaitGroup
		// probes answer here, not in peerCache.probe, which the loop below reads while they run
		probed = map[string]probeResult{}
	)
	add := func(p peerInfo) { mu.Lock(); out = append(out, p); mu.Unlock() }
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	if st := tailscaleStatus(ctx, true); st != nil && os.Getenv("CRONHOP_FLEET_VIA") != "tailcat" {
		direct := &http.Client{Timeout: 3 * time.Second}
		for _, p := range st.Peer {
			if len(p.TailscaleIPs) == 0 {
				continue
			}
			ip := p.TailscaleIPs[0].String()
			base := "http://" + net.JoinHostPort(ip, fleetPort())
			dns := strings.TrimSuffix(p.DNSName, ".")
			pi := peerInfo{Name: strings.Split(dns, ".")[0], Via: "tailscale", Where: dns, OS: p.OS, Online: p.Online, Seen: p.LastSeen, base: base, hc: direct}
			pr, known := peerCache.probe[ip]
			if !p.Online || known && time.Since(pr.at) < time.Minute {
				if pr.hello != nil || pr.refused != "" {
					pi.Error = pr.refused
					add(pi)
				}
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				var h helloInfo
				err := fleetCall(ctx, direct, "GET", base+"/api/fleet/hello", &h)
				mu.Lock()
				var refused *fleetRefusal
				switch {
				case err == nil:
					probed[ip] = probeResult{at: time.Now(), hello: &h}
					out = append(out, pi)
				case errors.As(err, &refused):
					probed[ip] = probeResult{at: time.Now(), refused: refused.msg}
					pi.Error = refused.msg
					out = append(out, pi)
				default: // not running cronhop
					probed[ip] = probeResult{at: time.Now()}
				}
				mu.Unlock()
			}()
		}
	}
	for _, m := range cs.Machines {
		pi := peerInfo{Name: m.Name, Via: "tailcat", base: "http://cronhop", hc: tailcatHTTP(m.Address, cs.Key)}
		wg.Add(1)
		go func() {
			defer wg.Done()
			var h helloInfo
			if fleetCall(ctx, pi.hc, "GET", pi.base+"/api/fleet/hello", &h) == nil {
				pi.Online, pi.OS, pi.Seen = true, h.OS, time.Now()
			}
			add(pi)
		}()
	}
	wg.Wait()
	for ip, pr := range probed {
		peerCache.probe[ip] = pr
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Name < out[k].Name })
	// shortcut: two machines with the same name (one per transport) can't both be picked; rename one to fix.
	peerCache.at, peerCache.list = time.Now(), out
	return out, nil
}

func forgetPeers() {
	peerCache.Lock()
	peerCache.at = time.Time{}
	peerCache.Unlock()
}

// addMachine pairs a tailcat member with this controller and remembers it.
func addMachine(ctx context.Context, address, name string) (string, error) {
	address = strings.TrimSpace(address)
	if _, err := tailcat.ParseAddr(tailcat.Addr(address)); err != nil {
		return "", errors.New("that isn't a tailcat address (run `cronhop fleet join` on the machine to get one)")
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if name != "" && !hostLabelRe.MatchString(name) {
		return "", errors.New("machine names use letters, digits and -")
	}
	cs, err := loadController()
	if err != nil {
		return "", err
	}
	for _, m := range cs.Machines {
		if m.Address == address {
			return "", fmt.Errorf("that machine is already in the fleet, as %s", m.Name)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	var res struct{ Name string }
	if err := fleetCall(ctx, tailcatHTTP(address, cs.Key), "POST", "http://cronhop/api/fleet/claim", &res); err != nil {
		dropTailcat(address)
		if errors.Is(err, context.DeadlineExceeded) {
			err = errors.New("no answer; is cronhop running there, with `cronhop fleet join`?")
		}
		return "", fmt.Errorf("couldn't pair: %v", err)
	}
	if name == "" {
		name = orDefault(res.Name, "machine")
	}
	base, taken := name, func(n string) bool {
		return slices.ContainsFunc(cs.Machines, func(m fleetMachine) bool { return m.Name == n })
	}
	for i := 2; taken(name); i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	cs.Machines = append(cs.Machines, fleetMachine{name, address})
	forgetPeers()
	return name, saveController(cs)
}

func removeMachine(name string) error {
	cs, err := loadController()
	if err != nil {
		return err
	}
	i := slices.IndexFunc(cs.Machines, func(m fleetMachine) bool { return m.Name == name })
	if i < 0 {
		return fmt.Errorf("no machine called %s (machines on Tailscale leave when cronhop there leaves the fleet)", name)
	}
	dropTailcat(cs.Machines[i].Address)
	cs.Machines = slices.Delete(cs.Machines, i, i+1)
	forgetPeers()
	return saveController(cs)
}

// resetMember gives a tailcat member a new address and forgets its controller.
func resetMember() error {
	memberMu.Lock()
	defer memberMu.Unlock()
	return os.Remove(memberKeyPath())
}

// proxyPeer forwards a dashboard API call to another machine in the fleet.
func proxyPeer(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]string{"error": msg})
	}
	peers, err := fleetPeers(r.Context())
	if err != nil {
		fail(http.StatusBadRequest, err.Error())
		return
	}
	i := slices.IndexFunc(peers, func(p peerInfo) bool { return p.Name == r.PathValue("peer") })
	if i < 0 { // only machines in the fleet, never an arbitrary address
		fail(http.StatusNotFound, "no machine called "+r.PathValue("peer")+" in the fleet")
		return
	}
	p := peers[i]
	u := p.base + "/api/" + r.PathValue("rest")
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
	req.Header.Set("X-Cronhop", "controller")
	hc := p.hc
	if p.Via == "tailscale" {
		hc = http.DefaultClient // the 3s probe timeout is too short for running a job
	}
	resp, err := hc.Do(req)
	if err != nil {
		fail(http.StatusBadGateway, fmt.Sprintf("%s didn't answer: %v", p.Name, err))
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden && !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		fail(http.StatusForbidden, p.Name+": "+strings.TrimSpace(string(b)))
		return
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, io.LimitReader(resp.Body, 8<<20))
}

// fleetCandidate is a device on the tailnet that could join the fleet but hasn't.
type fleetCandidate struct {
	Name    string `json:"name"`
	OS      string `json:"os"`
	Online  bool   `json:"online"`
	Command string `json:"command"` // what to run on it to join
}

// joinCommand is the one command that installs cronhop on a machine and joins this fleet.
func joinCommand(goos string) string {
	if goos == "macOS" || goos == "darwin" {
		return "brew install h4ux/cronhop/cronhop && brew services start cronhop && cronhop fleet join --yes"
	}
	return "curl -fsSL https://raw.githubusercontent.com/h4ux/cronhop/main/install.sh | sh -s -- --join"
}

// fleetCandidates lists the Linux and Mac devices on the tailnet that aren't in the fleet (phones, TVs and the like
// can't run cronhop). Machines that run cronhop but turn this controller away are in fleetPeers, with the reason.
func fleetCandidates(ctx context.Context) ([]fleetCandidate, error) {
	st := tailscaleStatus(ctx, true)
	if st == nil {
		return nil, errors.New("Tailscale isn't running here, so there's nothing to scan; add machines by their tailcat address")
	}
	peers, err := fleetPeers(ctx)
	if err != nil {
		return nil, err
	}
	in := map[string]bool{}
	for _, p := range peers {
		in[p.Name] = true
	}
	out := []fleetCandidate{}
	for _, p := range st.Peer {
		name := strings.Split(strings.TrimSuffix(p.DNSName, "."), ".")[0]
		if in[name] || name == "" || (p.OS != "linux" && p.OS != "macOS") {
			continue
		}
		out = append(out, fleetCandidate{name, p.OS, p.Online, joinCommand(p.OS)})
	}
	sort.Slice(out, func(i, k int) bool {
		if out[i].Online != out[k].Online {
			return out[i].Online
		}
		return out[i].Name < out[k].Name
	})
	return out, nil
}

// A knock is a controller that tried to reach this member over Tailscale and was turned away. Controllers look in
// on every device about once a minute, so this finds the controller even when Tailscale's access rules don't let
// this machine reach it.
type knock struct {
	Name  string    `json:"name"`
	Allow string    `json:"allow"`
	At    time.Time `json:"at"`
}

var knockMu sync.Mutex

func knocksPath() string { return filepath.Join(fleetDir(), "knocks.json") }

func recordKnock(who *apitype.WhoIsResponse) {
	name := "a controller"
	if who.Node != nil && who.Node.Name != "" {
		name = strings.Split(who.Node.Name, ".")[0]
	}
	k := knock{name, allowName(who), time.Now()}
	knockMu.Lock()
	defer knockMu.Unlock()
	var ks []knock
	readJSONFile(knocksPath(), &ks)
	ks = slices.DeleteFunc(ks, func(o knock) bool { return o.Name == k.Name || time.Since(o.At) > 24*time.Hour })
	ks = append(ks, k)
	if len(ks) > 10 {
		ks = ks[len(ks)-10:]
	}
	writeJSONFile(knocksPath(), ks)
}

// recentKnocks are the controllers turned away here in the last day, newest first.
func recentKnocks() []knock {
	knockMu.Lock()
	defer knockMu.Unlock()
	var ks []knock
	readJSONFile(knocksPath(), &ks)
	ks = slices.DeleteFunc(ks, func(k knock) bool { return time.Since(k.At) > 24*time.Hour })
	slices.Reverse(ks)
	return ks
}

// withKnocks adds controllers that knocked here and were turned away: found even when this machine can't reach them.
func withKnocks(found []foundController, allow []string) []foundController {
	for _, k := range recentKnocks() {
		if !slices.ContainsFunc(found, func(f foundController) bool { return f.Name == k.Name }) {
			found = append(found, foundController{Name: k.Name, Allow: k.Allow, Allowed: slices.Contains(allow, k.Allow)})
		}
	}
	return found
}

// setAllowed adds or removes a login or tag:name in tailnet_allow.
func setAllowed(path, name string, on bool) error {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, " \t\n\"") {
		return errors.New("allow a Tailscale login (you@example.com) or a tag (tag:name)")
	}
	return updateConfig(path, func(g *globals, jobs []*Job) ([]*Job, error) {
		g.TailnetAllow = slices.DeleteFunc(g.TailnetAllow, func(a string) bool { return a == name })
		if on {
			g.TailnetAllow = append(g.TailnetAllow, name)
		}
		return jobs, nil
	})
}

// setFleetPort saves fleet_port (8786 is the default, so it isn't written).
func setFleetPort(path string, n int) error {
	return updateConfig(path, func(g *globals, jobs []*Job) ([]*Job, error) {
		g.FleetPort = n
		if strconv.Itoa(n) == defaultFleetPort {
			g.FleetPort = 0
		}
		return jobs, nil
	})
}

// portFree reports whether this machine could serve the fleet on port: on its Tailscale addresses when Tailscale
// runs, else on all addresses. The port cronhop's fleet already uses here counts as free.
func portFree(ctx context.Context, port string) error {
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return errors.New("a port is a number from 1 to 65535")
	}
	fl.Lock()
	serving := fl.stop != nil && strings.HasSuffix(fl.ips, ":"+port)
	fl.Unlock()
	if serving {
		return nil
	}
	hosts := []string{""}
	if st := tailscaleStatus(ctx, false); st != nil {
		hosts = hosts[:0]
		for _, ip := range st.Self.TailscaleIPs {
			hosts = append(hosts, ip.String())
		}
	}
	for _, h := range hosts {
		ln, err := net.Listen("tcp", net.JoinHostPort(h, port))
		if err != nil {
			if errors.Is(err, syscall.EADDRINUSE) {
				return fmt.Errorf("port %s is already used by another program on this machine", port)
			}
			return err
		}
		ln.Close()
	}
	return nil
}
