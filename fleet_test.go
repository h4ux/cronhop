package main

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"tailscale.com/ipn/ipnstate"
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
