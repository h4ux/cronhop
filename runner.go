package main

import (
	"context"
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
	if j.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, j.Timeout)
		defer cancel()
	}
	kind, err := j.kind()
	if err != nil {
		return err
	}
	if kind == "http" {
		err = runHTTP(ctx, j, out)
	} else {
		err = runCmd(ctx, j, kind, out)
	}
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("timed out after %s", j.Timeout)
	}
	return err
}

func runCmd(ctx context.Context, j *Job, kind string, out io.Writer) error {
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
	cmd.Stdout, cmd.Stderr = out, out
	// shortcut: on timeout only the direct child is killed; grandchildren may linger. Use process groups if that bites.
	cmd.WaitDelay = 5 * time.Second
	return cmd.Run()
}

func runHTTP(ctx context.Context, j *Job, out io.Writer) error {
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
		return err
	}
	req.Header.Set("User-Agent", "cronhop")
	for k, v := range j.Headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	fmt.Fprintln(out, resp.Status)
	io.Copy(out, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 400 {
		return fmt.Errorf("http %s", resp.Status)
	}
	return nil
}
