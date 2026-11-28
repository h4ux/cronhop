package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "jobs.toml")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadConfig(t *testing.T) {
	jobs, err := loadConfig(writeConfig(t, `
[[job]]
name = "a"
schedule = "@every 5m"
command = "true"
timeout = "30m"
[[job]]
name = "b"
schedule = "0 3 * * *"
target = "https://example.com/x"
`))
	if err != nil {
		t.Fatal(err)
	}
	if jobs[0].Timeout != 30*time.Minute || jobs[0].Target != "local" || jobs[0].OnMissed != "run-once" {
		t.Fatalf("defaults/duration wrong: %+v", jobs[0])
	}

	bad := map[string]string{
		"bad name":     `name = "../x"` + "\nschedule = \"@daily\"\ncommand = \"x\"",
		"bad schedule": `name = "x"` + "\nschedule = \"nope\"\ncommand = \"x\"",
		"no command":   `name = "x"` + "\nschedule = \"@daily\"",
		"bad target":   `name = "x"` + "\nschedule = \"@daily\"\ncommand = \"x\"\ntarget = \"ftp://h\"",
		"ssh option":   `name = "x"` + "\nschedule = \"@daily\"\ncommand = \"x\"\ntarget = \"ssh://-oProxyCommand=evil\"",
		"unknown key":  `name = "x"` + "\nschedule = \"@daily\"\ncommand = \"x\"\ncomand = \"typo\"",
	}
	for name, body := range bad {
		if _, err := loadConfig(writeConfig(t, "[[job]]\n"+body)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	dup := "[[job]]\nname=\"x\"\nschedule=\"@daily\"\ncommand=\"x\"\n"
	if _, err := loadConfig(writeConfig(t, dup+dup)); err == nil {
		t.Error("duplicate: expected error")
	}
}

func TestDue(t *testing.T) {
	s, _ := parser.Parse("@every 1h")
	next := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	if run, n := due(next, next.Add(-time.Second), "run-once", s); run || !n.Equal(next) {
		t.Error("ran early")
	}
	if run, _ := due(next, next.Add(time.Second), "skip", s); !run {
		t.Error("on-time run skipped")
	}
	late := next.Add(5 * time.Hour) // woke from sleep
	if run, n := due(next, late, "skip", s); run || !n.After(late) {
		t.Error("skip policy ran a missed job")
	}
	if run, n := due(next, late, "run-once", s); !run || !n.After(late) {
		t.Error("run-once should run once and move on")
	}
}

func TestExecute(t *testing.T) {
	var out bytes.Buffer
	if err := execute(context.Background(), &Job{Target: "local", Command: "echo hi"}, &out); err != nil || out.String() != "hi\n" {
		t.Fatalf("local: %v %q", err, out.String())
	}
	if err := execute(context.Background(), &Job{Target: "local", Command: "exit 3"}, &out); err == nil {
		t.Fatal("exit 3 should fail")
	}
	err := execute(context.Background(), &Job{Target: "local", Command: "sleep 5", Timeout: 100 * time.Millisecond}, &out)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	if err := execute(context.Background(), &Job{Target: srv.URL + "/ok"}, &out); err != nil {
		t.Fatalf("http ok: %v", err)
	}
	if err := execute(context.Background(), &Job{Target: srv.URL + "/bad"}, &out); err == nil {
		t.Fatal("http 500 should fail")
	}
}

func TestRunJobHistory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	j := &Job{Name: "h", Target: "local", Command: "echo logged"}
	for i := 0; i < 2; i++ {
		if r := runJob(context.Background(), j, nil); !r.OK {
			t.Fatal(r.Error)
		}
		time.Sleep(2 * time.Millisecond) // distinct log file names
	}
	runs, err := readRuns()
	if err != nil || len(runs) != 2 {
		t.Fatalf("runs: %v %d", err, len(runs))
	}
	b, _ := os.ReadFile(runs[1].Log)
	if string(b) != "logged\n" {
		t.Fatalf("log: %q", b)
	}
}

func TestParseCrontab(t *testing.T) {
	src := `# comment
MAILTO=me
*/5 * * * *  /opt/backup.sh  --full
@daily  curl -s https://example.com/ping
@reboot /bin/start
0 3 * * * /opt/backup.sh
bad line
`
	taken := map[string]bool{"curl": true}
	jobs, warns := parseCrontab([]byte(src), "ssh://deploy@prod", taken)
	if len(jobs) != 3 || len(warns) != 3 {
		t.Fatalf("jobs=%d warns=%v", len(jobs), warns)
	}
	want := []struct{ name, sched, cmd string }{
		{"backup.sh", "*/5 * * * *", "/opt/backup.sh  --full"},
		{"curl-2", "@daily", "curl -s https://example.com/ping"},
		{"backup.sh-2", "0 3 * * *", "/opt/backup.sh"},
	}
	for i, w := range want {
		j := jobs[i]
		if j.Name != w.name || j.Schedule != w.sched || j.Command != w.cmd || j.Target != "ssh://deploy@prod" {
			t.Errorf("job %d = %+v", i, j)
		}
	}
}

func TestImportAppends(t *testing.T) {
	path := writeConfig(t, exampleConfig)
	src := filepath.Join(t.TempDir(), "crontab")
	os.WriteFile(src, []byte("0 * * * * echo \"quoted\" 'x'\n"), 0o600)
	if err := importCmd(path, src, ""); err != nil {
		t.Fatal(err)
	}
	jobs, err := loadConfig(path)
	if err != nil || len(jobs) != 2 || jobs[1].Command != `echo "quoted" 'x'` || jobs[1].Paused {
		t.Fatalf("after import: %v %+v", err, jobs)
	}
	b, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(b), "# cronhop jobs.") {
		t.Fatal("import must keep the existing file contents")
	}
}
