package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWebAPI(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := writeConfig(t, "[[job]]\nname=\"hi\"\nschedule=\"@daily\"\ncommand=\"echo web\"\n")
	srv := httptest.NewServer(webHandler(context.Background(), path, "secret-token-0123456789abcdef0123"))
	defer srv.Close()

	call := func(method, p, token string) (int, []byte) {
		req, _ := http.NewRequest(method, srv.URL+p, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var b bytes.Buffer
		b.ReadFrom(resp.Body)
		return resp.StatusCode, b.Bytes()
	}
	tok := "secret-token-0123456789abcdef0123"

	if code, _ := call("GET", "/", ""); code != 200 {
		t.Fatalf("page: %d", code)
	}
	for _, p := range []string{"/api/jobs", "/api/history"} {
		if code, _ := call("GET", p, ""); code != 401 {
			t.Fatalf("%s without token: %d", p, code)
		}
		if code, _ := call("GET", p, "wrong"); code != 401 {
			t.Fatalf("%s wrong token: %d", p, code)
		}
	}
	if code, b := call("POST", "/api/jobs/hi/run", tok); code != 200 {
		t.Fatalf("run: %d %s", code, b)
	}
	var hist []Run
	for i := 0; i < 50 && len(hist) == 0; i++ { // the run is async
		time.Sleep(20 * time.Millisecond)
		_, b := call("GET", "/api/history?job=hi", tok)
		json.Unmarshal(b, &hist)
	}
	if len(hist) != 1 || !hist[0].OK || strings.Contains(hist[0].Log, "/") {
		t.Fatalf("history: %+v", hist)
	}
	_, b := call("GET", "/api/log?job=hi&file="+hist[0].Log, tok)
	if !strings.Contains(string(b), "web") {
		t.Fatalf("log: %s", b)
	}
	if code, _ := call("GET", "/api/log?job=hi&file=../../web-token", tok); code != 400 {
		t.Fatalf("path traversal allowed: %d", code)
	}
	call("POST", "/api/jobs/hi/pause", tok)
	var jobs []jobView
	_, b = call("GET", "/api/jobs", tok)
	json.Unmarshal(b, &jobs)
	if len(jobs) != 1 || jobs[0].Paused != "manual" || jobs[0].Last == nil {
		t.Fatalf("jobs after pause: %s", b)
	}
	if code, _ := call("POST", "/api/jobs/nope/run", tok); code != 400 {
		t.Fatalf("unknown job: %d", code)
	}
}

func TestServiceFiles(t *testing.T) {
	unit := systemdUnit([]string{"/opt/my dir/cronhop", "daemon", "--web", "127.0.0.1:8787"},
		map[string]string{"PATH": `/a:/b$c%d"e`}, false)
	for _, want := range []string{
		`ExecStart="/opt/my dir/cronhop" "daemon" "--web" "127.0.0.1:8787"`,
		`Environment="PATH=/a:/b$$c%%d\"e"`,
		"WantedBy=default.target",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit missing %q:\n%s", want, unit)
		}
	}
	plist := launchdPlist([]string{"/x/cronhop", "tray"}, map[string]string{"PATH": "/a&b<c"}, "/tmp/l.log")
	if err := xml.Unmarshal([]byte(plist), new(struct{})); err != nil || !strings.Contains(plist, "/a&amp;b&lt;c") {
		t.Fatalf("plist not valid XML: %v\n%s", err, plist)
	}
}

func TestIcon(t *testing.T) {
	for _, template := range []bool{true, false} {
		img, err := png.Decode(bytes.NewReader(renderIcon(44, template)))
		if err != nil {
			t.Fatal(err)
		}
		// center of the hop dot (50,14) must be solid; the template crop starts at 8 with 48 units
		x, y := 50.0, 14.0
		if template {
			x, y = (x-8)*44/48, (y-8)*44/48
		} else {
			x, y = x*44/64, y*44/64
		}
		if _, _, _, a := img.At(int(x), int(y)).RGBA(); a < 0xf000 {
			t.Fatalf("template=%v: hop dot not drawn (alpha %x)", template, a)
		}
		if _, _, _, a := img.At(0, 43).RGBA(); template && a != 0 {
			t.Fatal("template icon corner should be transparent")
		}
	}
}

func TestSchedulerLock(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := lockScheduler(); err != nil {
		t.Fatal(err)
	}
	if err := lockScheduler(); err != errLocked {
		t.Fatalf("second scheduler got the lock: %v", err)
	}
}
