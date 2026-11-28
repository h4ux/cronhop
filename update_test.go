package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewer(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"v0.4.0", "v0.3.0", true}, {"v0.3.10", "v0.3.9", true}, {"v1.0.0", "v0.99.99", true},
		{"v0.3.0", "v0.3.0", false}, {"v0.2.9", "v0.3.0", false}, {"v0.4.0", "dev", false},
		{"0.4.0", "v0.3.0", true}, {"v0.4.0-rc1", "v0.3.0", true}, {"garbage", "v0.3.0", false},
	}
	for _, c := range cases {
		if got := newer(c.a, c.b); got != c.want {
			t.Errorf("newer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestUpdateCheck(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var hits atomic.Int32
	latest := "v0.4.0"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte(`{"tag_name":"` + latest + `","html_url":"https://example.com/notes"}`))
	}))
	defer srv.Close()
	oldAPI, oldVer, oldNotify := releaseAPI, version, desktopNotify
	defer func() { releaseAPI, version, desktopNotify = oldAPI, oldVer, oldNotify }()
	releaseAPI, version = srv.URL, "v0.3.0"
	var notes []string
	desktopNotify = func(m string) { notes = append(notes, m) }

	u := checkUpdate(context.Background())
	if !u.Available || u.Latest != "v0.4.0" || u.URL != "https://example.com/notes" || u.How == "" {
		t.Fatalf("check: %+v", u)
	}
	if r := readUpdateInfo(); !r.Available || r.CheckedAt.IsZero() {
		t.Fatalf("saved info: %+v", r)
	}

	// the daily loop: notifies once, and doesn't ask GitHub again within 24h
	runLoop := func(path string, d time.Duration) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { updateLoop(ctx, path); close(done) }()
		time.Sleep(d)
		cancel()
		<-done
	}
	path := writeConfig(t, "")
	saveUpdateInfo(updateInfo{}) // pretend it was never checked
	runLoop(path, 200*time.Millisecond)
	if len(notes) != 1 || readUpdateInfo().Notified != "v0.4.0" {
		t.Fatalf("notifications: %v", notes)
	}
	before := hits.Load()
	runLoop(path, 100*time.Millisecond)
	if hits.Load() != before || len(notes) != 1 {
		t.Fatal("checked or notified again within a day")
	}

	// turned off in the config: no request at all
	saveUpdateInfo(updateInfo{})
	off := writeConfig(t, "check_updates = false\n")
	if _, err := loadConfig(off); err != nil {
		t.Fatalf("check_updates should be a known key: %v", err)
	}
	before = hits.Load()
	runLoop(off, 100*time.Millisecond)
	if hits.Load() != before {
		t.Fatal("checked although check_updates = false")
	}

	// up to date, and a dev build never sees updates
	latest = "v0.3.0"
	if u := checkUpdate(context.Background()); u.Available || u.Error != "" {
		t.Fatalf("same version: %+v", u)
	}
	version, latest = "dev", "v9.9.9"
	if u := checkUpdate(context.Background()); u.Available {
		t.Fatal("dev build offered an update")
	}
}

func TestSettingsKeepUpdateChoice(t *testing.T) {
	path := writeConfig(t, "[[job]]\nname=\"a\"\nschedule=\"@daily\"\ncommand=\"x\"\n")
	off := false
	if err := updateConfig(path, func(g *globals, jobs []*Job) ([]*Job, error) { g.CheckUpdates = &off; return jobs, nil }); err != nil {
		t.Fatal(err)
	}
	// another save (like editing a job) must keep the setting
	if err := updateConfig(path, func(_ *globals, jobs []*Job) ([]*Job, error) { return jobs, nil }); err != nil {
		t.Fatal(err)
	}
	if readGlobals(path).updatesOn() {
		t.Fatal("check_updates = false was lost")
	}
}
