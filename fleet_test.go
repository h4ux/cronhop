package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

func TestFleetConfig(t *testing.T) {
	if _, err := loadConfig(writeConfig(t, "fleet = \"boss\"\n")); err == nil {
		t.Fatal("fleet = boss accepted")
	}
	p := writeConfig(t, "tailnet = true\n[[job]]\nname = \"a\"\nschedule = \"@hourly\"\ncommand = \"true\"\n")
	if _, err := loadConfig(p); err != nil {
		t.Fatal(err)
	}
	if r := readGlobals(p).fleetRole(); r != "member" {
		t.Fatalf("v0.8 tailnet = true is %q, want member", r)
	}
	for path, blocked := range map[string]bool{"/api/fleet/hello": false, "/api/jobs": false,
		"/api/fleet": true, "/api/fleet/claim": true, "/api/fleet/machines": true, "/api/peers": true, "/api/peers/x/jobs": true,
		"/api/secrets/X/value": true, "/api/secrets/X": false} {
		if fleetBlocked(path) != blocked {
			t.Errorf("fleetBlocked(%s) = %v", path, !blocked)
		}
	}
}

func TestClaimMember(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	a, b := key.NewNode().Public(), key.NewNode().Public()
	if code, _ := claimMember(a, false); code != http.StatusForbidden {
		t.Fatalf("unpaired, not claiming: %d, want 403", code)
	}
	if code, _ := claimMember(a, true); code != http.StatusOK {
		t.Fatalf("first claim: %d", code)
	}
	if code, _ := claimMember(a, false); code != 0 {
		t.Fatalf("controller after pairing: %d, want through", code)
	}
	if code, _ := claimMember(b, true); code != http.StatusForbidden {
		t.Fatalf("second controller's claim: %d, want 403", code)
	}
	if code, _ := claimMember(a, true); code != http.StatusOK {
		t.Fatalf("claiming again is fine: %d", code)
	}
	if err := resetMember(); err != nil {
		t.Fatal(err)
	}
	if code, _ := claimMember(b, true); code != http.StatusOK {
		t.Fatalf("after reset, a new controller pairs: %d", code)
	}
}

// TestTailcatFleet pairs a member and a controller in one process over real tailcat relays (needs the internet).
func TestTailcatFleet(t *testing.T) {
	if os.Getenv("CRONHOP_TAILCAT_TEST") == "" {
		t.Skip("set CRONHOP_TAILCAT_TEST=1 to test over tailcat's public relays")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	old := tailscaleStatus
	tailscaleStatus = func(context.Context, bool) *ipnstate.Status { return nil } // as on a machine without Tailscale
	defer func() { tailscaleStatus = old }()
	p := writeConfig(t, "fleet = \"controller\"\n[[job]]\nname = \"hello\"\nschedule = \"@hourly\"\ncommand = \"echo hi\"\n")
	t.Setenv("CRONHOP_CONFIG", p)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	token, err := webToken()
	if err != nil {
		t.Fatal(err)
	}
	fleetStep(ctx, "member", webHandler(ctx, p, token), token)
	defer fleetStop()
	fl.Lock()
	info := fl.info
	fl.Unlock()
	if info.State != "ready" || info.Via != "tailcat" || !strings.HasPrefix(info.Address, "tc") || info.Paired {
		t.Fatalf("member info: %+v", info)
	}

	name, err := addMachine(ctx, info.Address, "box")
	if err != nil {
		t.Fatal(err)
	}
	peers, err := fleetPeers(ctx)
	if err != nil || len(peers) != 1 || peers[0].Name != name || !peers[0].Online {
		t.Fatalf("peers: %+v %v", peers, err)
	}
	var jobs []struct{ Name string }
	if err := fleetCall(ctx, peers[0].hc, "GET", peers[0].base+"/api/jobs", &jobs); err != nil || len(jobs) != 1 || jobs[0].Name != "hello" {
		t.Fatalf("jobs through tailcat: %+v %v", jobs, err)
	}
	var x any
	if err := fleetCall(ctx, peers[0].hc, "GET", peers[0].base+"/api/fleet", &x); err == nil || !strings.Contains(err.Error(), "on the machine itself") {
		t.Fatalf("the member's fleet settings through the fleet: %v", err)
	}

	// Another controller knowing the address is turned away now that this machine is paired.
	other, cancel2 := context.WithTimeout(ctx, 8*time.Second)
	defer cancel2()
	if err := fleetCall(other, tailcatHTTP(info.Address, key.NewNode()), "GET", "http://cronhop/api/fleet/hello", &x); err == nil {
		t.Fatal("a second controller got in")
	}
}

func TestFindControllers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(helloInfo{Name: "boss", Role: "controller"})
	}))
	defer srv.Close()
	oldPort, oldStatus, oldWho := defaultFleetPort, tailscaleStatus, whoIs
	defer func() { defaultFleetPort, tailscaleStatus, whoIs = oldPort, oldStatus, oldWho }()
	_, defaultFleetPort, _ = net.SplitHostPort(srv.Listener.Addr().String())
	tailscaleStatus = func(context.Context, bool) *ipnstate.Status {
		return &ipnstate.Status{
			Self: &ipnstate.PeerStatus{UserID: 1, TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.1")}},
			User: map[tailcfg.UserID]tailcfg.UserProfile{1: {LoginName: "me@example.com"}},
			Peer: map[key.NodePublic]*ipnstate.PeerStatus{
				key.NewNode().Public(): {DNSName: "boss.example.ts.net.", Online: true, TailscaleIPs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
			},
		}
	}
	whoIs = func(context.Context, string) (*apitype.WhoIsResponse, error) {
		return &apitype.WhoIsResponse{Node: &tailcfg.Node{Tags: []string{"tag:ctl"}}, UserProfile: &tailcfg.UserProfile{LoginName: "tagged-devices"}}, nil
	}
	found, err := findControllers(context.Background(), nil)
	if err != nil || len(found) != 1 || found[0].Name != "boss" || found[0].Allow != "tag:ctl" || found[0].Allowed {
		t.Fatalf("not allowed yet: %+v %v", found, err)
	}
	if found, _ = findControllers(context.Background(), []string{"tag:ctl"}); len(found) != 1 || !found[0].Allowed {
		t.Fatalf("after allowing the tag: %+v", found)
	}
}

func TestKnocks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if len(recentKnocks()) != 0 {
		t.Fatal("knocks before any")
	}
	tagged := &apitype.WhoIsResponse{Node: &tailcfg.Node{Name: "boss.example.ts.net.", Tags: []string{"tag:ctl"}}, UserProfile: &tailcfg.UserProfile{}}
	person := &apitype.WhoIsResponse{Node: &tailcfg.Node{Name: "laptop.example.ts.net."}, UserProfile: &tailcfg.UserProfile{LoginName: "me@example.com"}}
	recordKnock(tagged)
	recordKnock(person)
	recordKnock(tagged) // again: one entry, now the newest
	ks := recentKnocks()
	if len(ks) != 2 || ks[0].Name != "boss" || ks[0].Allow != "tag:ctl" || ks[1].Allow != "me@example.com" {
		t.Fatalf("knocks: %+v", ks)
	}
}

func TestAllowNamePrefersCronhopTag(t *testing.T) {
	who := &apitype.WhoIsResponse{Node: &tailcfg.Node{Tags: []string{"tag:laptop", "tag:cronhop"}}, UserProfile: &tailcfg.UserProfile{}}
	if got := allowName(who); got != "tag:cronhop" {
		t.Fatalf("allowName = %s", got)
	}
	if acl := fleetACL("tag:server", "8800"); !strings.Contains(acl, "tag:server:8800") || !strings.Contains(acl, "tag:cronhop:8800") {
		t.Fatalf("the rule ignores the port it's given:\n%s", acl)
	}
	if acl := fleetACL("tag:server", "8786"); !strings.Contains(acl, `"tag:cronhop:8786"`) || !strings.Contains(acl, `"tag:server:8786"`) {
		t.Fatalf("acl:\n%s", acl)
	}
}

func TestFleetPort(t *testing.T) {
	p := writeConfig(t, "fleet_port = 9999\n")
	t.Setenv("CRONHOP_CONFIG", p)
	if fleetPort() != "9999" {
		t.Fatalf("fleetPort = %s", fleetPort())
	}
	if !strings.Contains(fleetACL("tag:server", fleetPort()), "tag:server:9999") {
		t.Fatal("the rule doesn't use the port")
	}
	if err := listenErr(fmt.Errorf("listen: %w", syscall.EADDRINUSE)); !strings.Contains(err.Error(), "cronhop fleet port") {
		t.Fatalf("taken port: %v", err)
	}
	if _, err := loadConfig(writeConfig(t, "fleet_port = 70000\n")); err == nil {
		t.Fatal("fleet_port 70000 accepted")
	}
}

func TestPortFree(t *testing.T) {
	old := tailscaleStatus
	tailscaleStatus = func(context.Context, bool) *ipnstate.Status { return nil }
	defer func() { tailscaleStatus = old }()
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, taken, _ := net.SplitHostPort(ln.Addr().String())
	if err := portFree(context.Background(), taken); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("taken port: %v", err)
	}
	if err := portFree(context.Background(), "0"); err == nil {
		t.Fatal("port 0 accepted")
	}
}
