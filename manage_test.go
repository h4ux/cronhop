package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSaveConfigRoundTrip(t *testing.T) {
	path := writeConfig(t, `
notify = "https://hooks.example.com/all"
[[job]]
name = "web"
schedule = "@hourly"
timezone = "Europe/Berlin"
target = "https://u:p@example.com/x"
method = "POST"
headers = { X-A = "1", "Content-Type" = "application/json" }
body = '{"a": "quote \" and newline\n"}'
timeout = "1h30m"
on_missed = "skip"
pause_after = 3
paused = true
[[job]]
name = "local"
schedule = "0 3 * * *"
command = "echo 'hi' && exit 0"
notify = "https://hooks.example.com/own"
`)
	before, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveConfig(path, readGlobals(path), before); err != nil {
		t.Fatal(err)
	}
	after, err := loadConfig(path)
	if err != nil {
		b, _ := os.ReadFile(path)
		t.Fatalf("saved config doesn't load: %v\n%s", err, b)
	}
	for i := range before {
		a, b := inputOf(before[i]), inputOf(after[i])
		if !reflect.DeepEqual(a, b) || before[i].Paused != after[i].Paused {
			t.Errorf("job %d changed:\n%+v\n%+v", i, a, b)
		}
	}
	if readGlobalNotify(path) != "https://hooks.example.com/all" || after[0].Notify != "https://hooks.example.com/all" {
		t.Error("top-level notify lost")
	}
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "pause_after = 0") {
		t.Error("unset options should not be written")
	}
	if _, err := os.Stat(path + ".bak"); err != nil {
		t.Error("no backup of the previous config")
	}
}

func TestManageAPI(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := writeConfig(t, "")
	tok := "secret-token-0123456789abcdef0123"
	srv := httptest.NewServer(webHandler(context.Background(), path, tok))
	defer srv.Close()
	call := func(method, p string, body any) (int, map[string]any, []byte) {
		var rd *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		} else {
			rd = bytes.NewReader(nil)
		}
		req, _ := http.NewRequest(method, srv.URL+p, rd)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var raw bytes.Buffer
		raw.ReadFrom(resp.Body)
		m := map[string]any{}
		json.Unmarshal(raw.Bytes(), &m)
		return resp.StatusCode, m, raw.Bytes()
	}

	// create
	if code, m, _ := call("PUT", "/api/jobs/backup", jobInput{Name: "backup", Schedule: "0 3 * * *", Target: "ssh://deploy@h:2222", Command: "/opt/b.sh", Timeout: "30m"}); code != 200 {
		t.Fatalf("create: %d %v", code, m)
	}
	// invalid input is rejected and nothing is saved
	if code, _, _ := call("PUT", "/api/jobs/bad", jobInput{Name: "bad", Schedule: "nope", Command: "x"}); code != 400 {
		t.Fatalf("bad schedule accepted: %d", code)
	}
	// duplicate name on create
	if code, _, _ := call("PUT", "/api/jobs/other", jobInput{Name: "backup", Schedule: "@daily", Command: "x"}); code != 400 {
		t.Fatalf("duplicate accepted: %d", code)
	}
	// edit + rename, keeping a manual pause from carrying over to a ghost name
	setPaused("backup", "manual", true)
	if code, m, _ := call("PUT", "/api/jobs/backup", jobInput{Name: "db-backup", Schedule: "@daily", Target: "local", Command: "echo hi"}); code != 200 {
		t.Fatalf("rename: %d %v", code, m)
	}
	jobs, err := loadConfig(path)
	if err != nil || len(jobs) != 1 || jobs[0].Name != "db-backup" || jobs[0].Target != "local" || readPaused()["backup"] != "" {
		t.Fatalf("after rename: %v %+v", err, jobs)
	}
	_, _, raw := call("GET", "/api/jobs/db-backup/config", nil)
	if !strings.Contains(string(raw), `"command":"echo hi"`) {
		t.Fatalf("config read: %s", raw)
	}
	// schedule preview
	_, _, raw = call("POST", "/api/schedule-preview", map[string]string{"schedule": "0 9 * * *", "timezone": "Asia/Tokyo"})
	var next []struct{ Time time.Time }
	if json.Unmarshal(raw, &next); len(next) != 6 || next[0].Time.In(time.FixedZone("JST", 9*3600)).Hour() != 9 {
		t.Fatalf("preview: %s", raw)
	}
	if code, _, _ := call("POST", "/api/schedule-preview", map[string]string{"schedule": "61 * * * *"}); code != 400 {
		t.Fatal("bad schedule preview should fail")
	}
	// import: preview saves nothing, import adds
	text := "*/5 * * * * /opt/sync.sh\nMAILTO=x\n"
	_, m, _ := call("POST", "/api/import", map[string]any{"text": text, "preview": true})
	if js, _ := m["jobs"].([]any); len(js) != 1 {
		t.Fatalf("import preview: %v", m)
	}
	if jobs, _ := loadConfig(path); len(jobs) != 1 {
		t.Fatal("preview saved jobs")
	}
	if code, m, _ := call("POST", "/api/import", map[string]any{"text": text}); code != 200 {
		t.Fatalf("import: %v", m)
	}
	if jobs, _ := loadConfig(path); len(jobs) != 2 || jobs[1].Name != "sync.sh" {
		t.Fatalf("after import: %+v", jobs)
	}
	if code, _, _ := call("POST", "/api/import", map[string]any{"source": "file:///etc/passwd"}); code != 400 {
		t.Fatal("import from a local file path must be refused over the web")
	}
	// settings
	if code, _, _ := call("PUT", "/api/settings", map[string]string{"notify": "not-a-url"}); code != 400 {
		t.Fatal("bad webhook accepted")
	}
	call("PUT", "/api/settings", map[string]string{"notify": "https://hooks.example.com/x"})
	if _, m, _ := call("GET", "/api/settings", nil); m["notify"] != "https://hooks.example.com/x" {
		t.Fatalf("settings: %v", m)
	}
	// delete
	if code, _, _ := call("DELETE", "/api/jobs/db-backup", nil); code != 200 {
		t.Fatal("delete failed")
	}
	if jobs, _ := loadConfig(path); len(jobs) != 1 {
		t.Fatalf("after delete: %+v", jobs)
	}
	// a broken hand edit is never overwritten
	os.WriteFile(path, []byte("[[job]\nbroken"), 0o600)
	if code, _, _ := call("PUT", "/api/jobs/x", jobInput{Name: "x", Schedule: "@daily", Command: "x"}); code != 400 {
		t.Fatal("saved over a broken config")
	}
	if b, _ := os.ReadFile(path); string(b) != "[[job]\nbroken" {
		t.Fatal("broken config was changed")
	}
}

func TestResumeClearsConfigPause(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := writeConfig(t, "[[job]]\nname=\"a\"\nschedule=\"@daily\"\ncommand=\"x\"\npaused=true\n")
	j, _ := findJobByName(path, "a")
	setPaused("a", "manual", true)
	if err := resumeJob(path, j); err != nil {
		t.Fatal(err)
	}
	if j, _ := findJobByName(path, "a"); j.Paused || readPaused()["a"] != "" {
		t.Fatal("resume left the job paused")
	}
}
