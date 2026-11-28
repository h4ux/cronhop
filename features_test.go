package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	desktopNotify = func(string) {}            // no popups while testing
	os.Setenv("CRONHOP_SECRETS", "file")       // never touch the real Keychain; TestKeychain opts in
	tmp, _ := os.MkdirTemp("", "cronhop-test") // nor the real state and config, even from a test that forgets t.Setenv
	os.Setenv("XDG_STATE_HOME", tmp)
	os.Setenv("XDG_CONFIG_HOME", tmp)
	os.Unsetenv("CRONHOP_CONFIG")
	code := m.Run()
	os.RemoveAll(tmp)
	os.Exit(code)
}

func TestTimezoneAndHTTPOptions(t *testing.T) {
	jobs, err := loadConfig(writeConfig(t, `
notify = "https://hooks.example.com/x"
[[job]]
name = "tz"
schedule = "0 9 * * *"
timezone = "Asia/Tokyo"
command = "true"
[[job]]
name = "post"
schedule = "@hourly"
target = "https://u:secret@example.com/hook"
method = "post"
headers = { X-Token = "abc" }
body = '{"a":1}'
`))
	if err != nil {
		t.Fatal(err)
	}
	next := jobs[0].sched.Next(time.Now())
	if tk := next.In(time.FixedZone("JST", 9*3600)); tk.Hour() != 9 {
		t.Fatalf("timezone ignored: %v", tk)
	}
	if jobs[1].Method != "POST" || jobs[0].Notify != "https://hooks.example.com/x" {
		t.Fatalf("method/notify default: %+v", jobs[1])
	}
	if strings.Contains(jobs[1].displayTarget(), "secret") {
		t.Fatal("password shown in list output")
	}

	bad := []string{
		"[[job]]\nname=\"x\"\nschedule=\"@daily\"\ncommand=\"x\"\nmethod=\"POST\"", // method on local
		"[[job]]\nname=\"x\"\nschedule=\"@daily\"\ncommand=\"x\"\ntimezone=\"Nowhere/City\"",
		"[[job]]\nname=\"x\"\nschedule=\"@daily\"\ncommand=\"x\"\nnotify=\"slack\"",
		"[[job]]\nname=\"x\"\nschedule=\"@daily\"\ntarget=\"https://h\"\nmethod=\"GE T\"",
	}
	for _, b := range bad {
		if _, err := loadConfig(writeConfig(t, b)); err == nil {
			t.Errorf("expected error for:\n%s", b)
		}
	}
}

func TestHTTPRequest(t *testing.T) {
	var got *http.Request
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got, gotBody = r, string(b)
	}))
	defer srv.Close()
	j := &Job{Target: strings.Replace(srv.URL, "http://", "http://u:p@", 1), Method: "PUT",
		Headers: map[string]string{"X-Token": "abc"}, Body: "hi"}
	if err := execute(context.Background(), j, io.Discard); err != nil {
		t.Fatal(err)
	}
	user, pass, _ := got.BasicAuth()
	if got.Method != "PUT" || got.Header.Get("X-Token") != "abc" || gotBody != "hi" || user != "u" || pass != "p" {
		t.Fatalf("request: %s %v %q %s:%s", got.Method, got.Header, gotBody, user, pass)
	}
}

func TestAlertsAndAutoPause(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var mu sync.Mutex
	var statuses []string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]string
		json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		statuses = append(statuses, m["status"])
		mu.Unlock()
	}))
	defer hook.Close()

	j := &Job{Name: "flaky", Target: "local", Command: "exit 1", Notify: hook.URL, PauseAfter: 2}
	for i := 0; i < 3; i++ {
		runJob(context.Background(), j, nil)
	}
	if readPaused()["flaky"] == "" {
		t.Fatal("not auto-paused after 2 failures")
	}
	setPaused("flaky", "", false)
	j.Command = "true"
	runJob(context.Background(), j, nil)
	runJob(context.Background(), j, nil)

	want := "failed,paused (auto: 2 failures in a row),recovered" // 3rd failure: already paused, no repeat
	if got := strings.Join(statuses, ","); got != want {
		t.Fatalf("alerts = %s, want %s", got, want)
	}
}
