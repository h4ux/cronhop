package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"
)

func TestSecrets(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := setSecret("API_TOKEN", "s3cr3t-value"); err != nil {
		t.Fatal(err)
	}
	if setSecret("1bad", "x") == nil || setSecret("OK", "") == nil {
		t.Fatal("bad name or empty value should be refused")
	}
	j := &Job{Name: "a", Target: "local", Command: "echo token={{secret.API_TOKEN}}"}
	sj, used, err := j.withSecrets()
	if err != nil || sj.Command != "echo token=s3cr3t-value" || j.Command == sj.Command {
		t.Fatalf("filled %q (%v), original must stay as written", sj.Command, err)
	}
	var b strings.Builder
	redacting(&b, used).Write([]byte("got s3cr3t-value back"))
	if b.String() != "got [secret] back" {
		t.Fatalf("redacted: %q", b.String())
	}
	// output and errors of a real run don't show it either
	if err := validateJob(j); err != nil {
		t.Fatal(err)
	}
	r := runJob(context.Background(), j, nil)
	log, _ := os.ReadFile(r.Log)
	if !r.OK || strings.Contains(string(log), "s3cr3t") || !strings.Contains(string(log), "token=[secret]") {
		t.Fatalf("log: %q", log)
	}
	t.Setenv("CRONHOP_SECRET_API_TOKEN", "from-env")
	if v, _ := getSecret("API_TOKEN"); v != "from-env" {
		t.Fatal("the environment should win")
	}
	if err := deleteSecret("API_TOKEN"); err != nil || len(secretNames()) != 0 {
		t.Fatal("delete", err)
	}
	if _, _, err := (&Job{Command: "{{secret.NOPE}}"}).withSecrets(); err == nil || !strings.Contains(err.Error(), "secret NOPE isn't set") {
		t.Fatalf("missing secret: %v", err)
	}
}

func validateJob(j *Job) error {
	if j.Schedule == "" && len(j.Rules) == 0 && len(j.After) == 0 {
		j.Schedule = "@daily"
	}
	return j.validate()
}

func TestLiftSecrets(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	jobs := []*Job{
		{Name: "a", Target: "https://www.example.com/x", Headers: map[string]string{"Authorization": "Bearer abc123", "Accept": "x"}},
		{Name: "b", Target: "https://api.example.com/y", Headers: map[string]string{"X-Api-Key": "k1"},
			When: &When{Target: "https://example.com/s", Headers: map[string]string{"Authorization": "Bearer abc123"}}},
		{Name: "c", Target: "https://example.com/z", Headers: map[string]string{"Authorization": "Bearer {{secret.KEEP}}"}},
	}
	names, err := liftSecrets(jobs, true)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(names) != "[EXAMPLE_COM_TOKEN EXAMPLE_COM_X_API_KEY]" {
		t.Fatalf("names %v", names)
	}
	if jobs[0].Headers["Authorization"] != "Bearer {{secret.EXAMPLE_COM_TOKEN}}" || jobs[0].Headers["Accept"] != "x" ||
		jobs[1].When.Headers["Authorization"] != "Bearer {{secret.EXAMPLE_COM_TOKEN}}" || // same token, same secret
		jobs[2].Headers["Authorization"] != "Bearer {{secret.KEEP}}" {
		t.Fatalf("headers: %v %v %v", jobs[0].Headers, jobs[1].When.Headers, jobs[2].Headers)
	}
	if v, _ := getSecret("EXAMPLE_COM_TOKEN"); v != "abc123" {
		t.Fatalf("stored %q", v)
	}
	// later, the same token again reuses the stored secret
	again := []*Job{{Name: "d", Target: "https://other.org/", Headers: map[string]string{"Authorization": "Bearer abc123"}}}
	if n, _ := liftSecrets(again, true); len(n) != 0 || again[0].Headers["Authorization"] != "Bearer {{secret.EXAMPLE_COM_TOKEN}}" {
		t.Fatalf("reuse: %v %v", n, again[0].Headers)
	}
}

func TestExpectAndRetries(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	body := `{"ok": false, "error": "upstream down"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
	defer srv.Close()
	path := writeConfig(t, fmt.Sprintf(`
[[job]]
name = "api"
schedule = "@daily"
target = %q
[job.expect]
path = "ok"
op = "equals"
value = "true"
`, srv.URL))
	jobs, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	r := runJob(context.Background(), jobs[0], nil)
	if r.OK || !strings.Contains(r.Error, `success check failed: "false" equals "true"`) {
		t.Fatalf("200 with ok=false should fail: %+v", r)
	}
	body = `{"ok": true}`
	if r := runJob(context.Background(), jobs[0], nil); !r.OK {
		t.Fatalf("ok=true should pass: %+v", r)
	}

	// fails once, then works: one retry saves the run
	flag := filepath.Join(t.TempDir(), "flag")
	j := &Job{Name: "flaky", Schedule: "@daily", Command: fmt.Sprintf("test -f %s && echo fine || { touch %s; exit 1; }", flag, flag),
		Retries: 2, RetryDelay: 10 * time.Millisecond}
	if err := j.validate(); err != nil {
		t.Fatal(err)
	}
	r = runJob(context.Background(), j, nil)
	log, _ := os.ReadFile(r.Log)
	if !r.OK || !strings.Contains(string(log), "attempt 1 of 3 failed") || !strings.Contains(string(log), "fine") {
		t.Fatalf("retry: %+v %s", r, log)
	}
	if (&Job{Name: "x", Schedule: "@daily", Command: "x", Retries: 11}).validate() == nil {
		t.Fatal("too many retries should be refused")
	}
}

func TestChains(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	out := filepath.Join(t.TempDir(), "out")
	path := writeConfig(t, fmt.Sprintf(`
[[job]]
name = "a"
schedule = "@daily"
command = "echo a >> %[1]s"
[[job]]
name = "b"
after = ["a"]
command = "echo b >> %[1]s"
[[job]]
name = "c"
after = ["b"]
command = "echo c >> %[1]s"
`, out))
	t.Setenv("CRONHOP_CONFIG", path)
	jobs, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !jobs[1].sched.Next(time.Now()).IsZero() {
		t.Fatal("a job with only after has no schedule of its own")
	}
	startRun(context.Background(), jobs[0])
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, _ := os.ReadFile(out)
		if string(b) == "a\nb\nc\n" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("chain output %q", b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	active.wg.Wait()
	for _, bad := range []string{
		"[[job]]\nname = \"a\"\nafter = [\"zz\"]\ncommand = \"x\"\n",
		"[[job]]\nname = \"a\"\nafter = [\"b\"]\ncommand = \"x\"\n[[job]]\nname = \"b\"\nafter = [\"a\"]\ncommand = \"x\"\n",
	} {
		if _, err := loadConfig(writeConfig(t, bad)); err == nil {
			t.Fatalf("should be refused:\n%s", bad)
		}
	}
}

func TestSystemCrons(t *testing.T) {
	user := parseSysCrontab([]byte("MAILTO=x\n# comment\n*/5 * * * * /opt/sync.sh --all\n@reboot /x\n@daily backup\n"), "crontab (you)", false, true)
	if len(user) != 2 || user[0].Schedule != "*/5 * * * *" || user[0].Command != "/opt/sync.sh --all" || user[1].Schedule != "@daily" || !user[0].Movable {
		t.Fatalf("user crontab: %+v", user)
	}
	sys := parseSysCrontab([]byte("SHELL=/bin/sh\n17 * * * * root cd / && run-parts --report /etc/cron.hourly\n0 4 * * * www-data /srv/clean\n"), "/etc/crontab", true, false)
	if len(sys) != 1 || sys[0].User != "www-data" || sys[0].Command != "/srv/clean" || sys[0].Movable {
		t.Fatalf("system crontab: %+v", sys)
	}

	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "crontab"), []byte("0 4 * * * root /srv/clean\n"), 0o644)
	os.MkdirAll(filepath.Join(dir, "cron.d"), 0o755)
	os.WriteFile(filepath.Join(dir, "cron.d", "certbot"), []byte("0 */12 * * * root certbot -q renew\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "cron.d", "old.bak"), []byte("0 1 * * * root ignored\n"), 0o644)
	defer func(a, b, c string, u func() ([]byte, error)) {
		sysCrontab, sysCronD, sysCronParts, userCrontab = a, b, c, u
	}(sysCrontab, sysCronD, sysCronParts, userCrontab)
	sysCrontab, sysCronD, sysCronParts = filepath.Join(dir, "crontab"), filepath.Join(dir, "cron.d"), dir
	userCrontab = func() ([]byte, error) { return []byte("30 2 * * * echo mine\n"), nil }
	all := systemCrons()
	if len(all) != 3 || !all[0].Movable || all[0].Command != "echo mine" || all[0].Next.IsZero() || all[0].ID == all[1].ID {
		t.Fatalf("all: %+v", all)
	}

	// copying a system entry makes a paused cronhop job; the original keeps running
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := writeConfig(t, "")
	j, err := adoptSysCron(path, all[2].ID, false)
	if err != nil || !j.Paused || j.Command != "certbot -q renew" {
		t.Fatalf("copy: %+v %v", j, err)
	}
	if _, err := adoptSysCron(path, all[2].ID, true); err == nil {
		t.Fatal("only your own crontab can be moved")
	}
}

func TestExport(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := writeConfig(t, `
[[job]]
name = "api"
schedule = "@daily"
target = "https://bob:hunter22@example.com/x"
notify = "https://hooks.example.com/T000/secret-hook"
[job.headers]
Authorization = "Bearer tok-999"
`)
	b, notes, err := exportConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, leak := range []string{"tok-999", "hunter22", "secret-hook"} {
		if strings.Contains(s, leak) {
			t.Fatalf("export leaks %q:\n%s", leak, s)
		}
	}
	if !strings.Contains(s, "{{secret.EXAMPLE_COM_TOKEN}}") || !strings.Contains(s, "REPLACE_ME") || len(notes) != 3 || len(secretNames()) != 0 {
		t.Fatalf("export:\n%s\nnotes %v", s, notes)
	}
	if jobs, warns := parseImport(b, "local", map[string]bool{}); len(jobs) != 1 || len(warns) != 0 {
		t.Fatalf("the export should import cleanly: %v", warns)
	}
}

func TestStatusPage(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := writeConfig(t, "[[job]]\nname = \"web\"\nschedule = \"@daily\"\ncommand = \"false\"\n")
	jobs, _ := loadConfig(path)
	runJob(context.Background(), jobs[0], nil)
	h := webHandler(context.Background(), path, strings.Repeat("t", 32))
	get := func(u string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", u, nil))
		return w
	}
	if get("/status").Code != 404 {
		t.Fatal("the status page is off by default")
	}
	os.WriteFile(path, []byte("status_page = true\n[[job]]\nname = \"web\"\nschedule = \"@daily\"\ncommand = \"false\"\n"), 0o600)
	if w := get("/status"); w.Code != 200 || !strings.Contains(w.Body.String(), "Some jobs are failing") || strings.Contains(w.Body.String(), "false") && strings.Contains(w.Body.String(), "command") {
		t.Fatalf("status: %d %s", w.Code, w.Body)
	}
	if w := get("/badge/web.svg"); w.Code != 200 || !strings.Contains(w.Body.String(), "failing") || w.Header().Get("Content-Type") != "image/svg+xml" {
		t.Fatalf("badge: %d %s", w.Code, w.Body)
	}
	if get("/badge/nope.svg").Code != 404 {
		t.Fatal("unknown job badge")
	}
}

func TestTailnetAllowed(t *testing.T) {
	who := func(login string, tags ...string) *apitype.WhoIsResponse {
		return &apitype.WhoIsResponse{Node: &tailcfg.Node{Tags: tags}, UserProfile: &tailcfg.UserProfile{LoginName: login}}
	}
	cases := []struct {
		w          *apitype.WhoIsResponse
		allow      []string
		selfTagged bool
		want       bool
	}{
		{who("me@x"), nil, false, true},                      // the owner
		{who("you@x"), nil, false, false},                    // someone else on a shared tailnet
		{who("you@x"), []string{"you@x"}, false, true},       // listed
		{who("tagged-devices", "tag:ci"), nil, false, false}, // a tagged device isn't the owner
		{who("tagged-devices", "tag:ci"), []string{"tag:ci"}, false, true},
		{who("me@x"), nil, true, false}, // a tagged node has no owner: list who may connect
		{&apitype.WhoIsResponse{}, []string{"me@x"}, false, false},
	}
	for i, c := range cases {
		if got := tailnetAllowed(c.w, "me@x", c.allow, c.selfTagged); got != c.want {
			t.Errorf("case %d: got %v", i, got)
		}
	}
}

// TestKeychain stores, reads and deletes a real Keychain item. Opt in with CRONHOP_TEST_KEYCHAIN=1 on a Mac.
func TestKeychain(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Getenv("CRONHOP_TEST_KEYCHAIN") == "" {
		t.Skip("set CRONHOP_TEST_KEYCHAIN=1 on macOS")
	}
	t.Setenv("CRONHOP_SECRETS", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	name := "CRONHOP_TEST_" + fmt.Sprint(time.Now().UnixNano())
	val := `a "quoted" value with spaces & $ymbols`
	if err := setSecret(name, val); err != nil {
		t.Fatal(err)
	}
	defer deleteSecret(name)
	if v, err := getSecret(name); err != nil || v != val {
		t.Fatalf("got %q %v", v, err)
	}
	if b, _ := os.ReadFile(secretsPath()); strings.Contains(string(b), "quoted") {
		t.Fatal("the value must not be in the names file")
	}
}

func TestWebTokenOnce(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	got := make(chan string, 8)
	for range 8 {
		go func() { tok, _ := webToken(); got <- tok }()
	}
	first := <-got
	for range 7 {
		if tok := <-got; tok != first || len(tok) < 32 {
			t.Fatalf("tokens differ: %q %q", first, tok)
		}
	}
}

func TestValidateTwice(t *testing.T) {
	for _, j := range []*Job{{Name: "a", Schedule: "@daily", Command: "x"}, {Name: "b", Schedule: "@daily", Target: "ssh://h", Command: "x"},
		{Name: "c", Schedule: "@daily", Target: "https://example.com"}} {
		if err := j.validate(); err != nil {
			t.Fatal(err)
		}
		if err := j.validate(); err != nil {
			t.Fatalf("second validate of %s: %v", j.Name, err)
		}
	}
}
