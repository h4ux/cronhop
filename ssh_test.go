package main

import (
	"context"
	"os"
	"strings"
	"testing"
)

// TestSSHReal runs against a real sshd: CI starts one (see .github/workflows/ci.yml). Locally:
// CRONHOP_SSH_TEST=ssh://you@host go test -run TestSSHReal
func TestSSHReal(t *testing.T) {
	target := os.Getenv("CRONHOP_SSH_TEST")
	if target == "" {
		t.Skip("set CRONHOP_SSH_TEST=ssh://user@host[:port]")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	j := &Job{Name: "remote", Schedule: "@daily", Target: target, Command: `echo "hello from $(hostname)" && exit 3`}
	if err := j.validate(); err != nil {
		t.Fatal(err)
	}
	r := runJob(context.Background(), j, nil)
	log, _ := os.ReadFile(r.Log)
	if r.OK || !strings.Contains(r.Error, "exit status 3") || !strings.Contains(string(log), "hello from") {
		t.Fatalf("remote run: %+v\n%s", r, log)
	}
	// a check step over SSH, reading JSON
	j.Command = "echo ran {{v}}"
	j.When = &When{Target: target, Command: `echo '{"v": "ok"}'`, Path: "v", Op: "equals", Value: "ok", Vars: map[string]string{"v": "v"}}
	if err := j.validate(); err != nil {
		t.Fatal(err)
	}
	r = runJob(context.Background(), j, nil)
	log, _ = os.ReadFile(r.Log)
	if !r.OK || !strings.Contains(string(log), "ran ok") {
		t.Fatalf("flow over ssh: %+v\n%s", r, log)
	}
	// importing that server's crontab
	data, untrusted, err := readSource(target)
	if err != nil || untrusted {
		t.Fatalf("crontab -l over ssh: %v", err)
	}
	jobs, _ := parseImport(data, target, map[string]bool{})
	if len(jobs) != 1 || jobs[0].Target != target || !strings.Contains(jobs[0].Command, "from-the-server-crontab") {
		t.Fatalf("imported %+v from %q", jobs, data)
	}
}
