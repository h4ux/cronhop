package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"
)

// execute runs a job once, writing its output to out.
func execute(ctx context.Context, j *Job, out io.Writer) error {
	_, err := executeOut(ctx, j, out, nil)
	return err
}

// executeOut is execute that also keeps the result (HTTP body or command stdout, up to 1 MB) in capture
// and returns the HTTP status or exit code, for success checks.
func executeOut(ctx context.Context, j *Job, out io.Writer, capture *bytes.Buffer) (status int, err error) {
	if j.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, j.Timeout)
		defer cancel()
	}
	kind, err := j.kind()
	if err != nil {
		return 0, err
	}
	if kind == "http" {
		status, err = runHTTP(ctx, j, out, capture)
	} else {
		status, err = runCmdOut(ctx, j, kind, out, capture)
	}
	if ctx.Err() == context.DeadlineExceeded {
		return status, fmt.Errorf("timed out after %s", j.Timeout)
	}
	return status, err
}

// limitWriter keeps the first n bytes written to it.
type limitWriter struct {
	b *bytes.Buffer
	n int
}

func (l limitWriter) Write(p []byte) (int, error) {
	if room := l.n - l.b.Len(); room > 0 {
		l.b.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func runCmdOut(ctx context.Context, j *Job, kind string, out io.Writer, capture *bytes.Buffer) (int, error) {
	stdout := out
	if capture != nil {
		stdout = io.MultiWriter(out, limitWriter{capture, 1 << 20})
	}
	err := runCmdW(ctx, j, kind, stdout, out)
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), err
	}
	return 0, err
}

func runCmd(ctx context.Context, j *Job, kind string, out io.Writer) error {
	return runCmdW(ctx, j, kind, out, out)
}

func runCmdW(ctx context.Context, j *Job, kind string, stdout, stderr io.Writer) error {
	var cmd *exec.Cmd
	if kind == "local" {
		cmd = exec.CommandContext(ctx, "/bin/sh", "-c", j.Command)
	} else {
		u, _ := url.Parse(j.Target) // validated in kind()
		args := []string{"-o", "BatchMode=yes"}
		if p := u.Port(); p != "" {
			args = append(args, "-p", p)
		}
		dest := u.Hostname()
		if u.User != nil {
			dest = u.User.Username() + "@" + dest
		}
		// System ssh so ~/.ssh/config, agent and jump hosts just work; "--" stops option parsing.
		cmd = exec.CommandContext(ctx, "ssh", append(args, "--", dest, j.Command)...)
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// shortcut: on timeout only the direct child is killed; grandchildren may linger. Use process groups if that bites.
	cmd.WaitDelay = 5 * time.Second
	return cmd.Run()
}

func runHTTP(ctx context.Context, j *Job, out io.Writer, capture *bytes.Buffer) (int, error) {
	method := j.Method
	if method == "" {
		method = http.MethodGet
	}
	var body io.Reader
	if j.Body != "" {
		body = strings.NewReader(j.Body)
	}
	req, err := http.NewRequestWithContext(ctx, method, j.Target, body) // Go sends URL user:pass as basic auth
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "cronhop")
	for k, v := range j.Headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	fmt.Fprintln(out, resp.Status)
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	out.Write(b[:min(len(b), 64<<10)]) // the log gets the first 64 KB; a success check can read up to 1 MB
	if capture != nil {
		capture.Write(b)
	}
	if resp.StatusCode >= 400 {
		return resp.StatusCode, fmt.Errorf("http %s", resp.Status)
	}
	return resp.StatusCode, nil
}
