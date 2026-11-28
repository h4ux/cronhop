package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// When is a job's check step: run something first, and run the job only if its result passes the condition.
// Values from a JSON result can be used in the job as {{name}}.
type When struct {
	Target  string            `toml:"target,omitempty" json:"target"` // http(s) URL, "local", or ssh://user@host (then Command)
	Command string            `toml:"command,omitempty" json:"command"`
	Method  string            `toml:"method,omitempty" json:"method"`
	Headers map[string]string `toml:"headers,omitempty" json:"headers"`
	Body    string            `toml:"body,omitempty" json:"body"`
	Path    string            `toml:"path,omitempty" json:"path"`   // JSON field like data.items.0.state; "" = the whole output; "@status" = HTTP status or exit code
	Op      string            `toml:"op,omitempty" json:"op"`       // see whenOps; "" = no condition (just read variables)
	Value   string            `toml:"value,omitempty" json:"value"` // compared with the field
	Vars    map[string]string `toml:"vars,omitempty" json:"vars"`   // variable name -> JSON field

	re  *regexp.Regexp
	loc *time.Location // the job's timezone, for "today"
}

var whenOps = map[string]string{
	"equals": "equals", "not_equals": "doesn't equal", "contains": "contains", "not_contains": "doesn't contain",
	"matches": "matches", "gt": ">", "gte": "≥", "lt": "<", "lte": "≤", "exists": "exists", "not_exists": "doesn't exist",
	"older_than": "is older than", "newer_than": "is newer than", "is_today": "is today", "not_today": "isn't today",
}

var (
	varNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	varRe     = regexp.MustCompile(`\{\{\s*([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`) // {{.Field}} (docker, go templates) is left alone
)

func (w *When) validate() error {
	if w.Target == "" {
		w.Target = "local"
	}
	kind, err := (&Job{Target: w.Target}).kind()
	if err != nil {
		return fmt.Errorf("check: %w", err)
	}
	if kind == "http" {
		w.Command = ""
		w.Method = strings.ToUpper(orDefault(w.Method, "GET"))
		if !methodRe.MatchString(w.Method) {
			return fmt.Errorf("check: bad method %q", w.Method)
		}
	} else {
		if strings.TrimSpace(w.Command) == "" {
			return errors.New("check: enter the command to run")
		}
		w.Method, w.Headers, w.Body = "", nil, ""
	}
	if _, ok := whenOps[w.Op]; !ok && w.Op != "" {
		return fmt.Errorf("check: unknown condition %q", w.Op)
	}
	switch w.Op {
	case "", "exists", "not_exists", "is_today", "not_today":
	case "matches":
		if w.re, err = regexp.Compile(w.Value); err != nil {
			return fmt.Errorf("check: bad pattern: %w", err)
		}
	case "gt", "gte", "lt", "lte":
		if _, err := strconv.ParseFloat(strings.TrimSpace(w.Value), 64); err != nil {
			return fmt.Errorf("check: %q isn't a number", w.Value)
		}
	case "older_than", "newer_than":
		if _, err := parseAge(w.Value); err != nil {
			return fmt.Errorf("check: %w", err)
		}
	}
	for name, path := range w.Vars {
		if !varNameRe.MatchString(name) || name == "value" || name == "status" {
			return fmt.Errorf("check: variable name %q: use letters, digits and _, and not value or status (those are built in)", name)
		}
		if strings.TrimSpace(path) == "" {
			return fmt.Errorf("check: variable %s needs a JSON field", name)
		}
	}
	return nil
}

func (w *When) describe() string {
	field := w.Path
	switch field {
	case "":
		field = "output"
	case "@status":
		field = "status"
	}
	if w.Op == "" {
		return "reads " + field
	}
	s := "if " + field + " " + whenOps[w.Op]
	if w.Op != "exists" && w.Op != "not_exists" && w.Op != "is_today" && w.Op != "not_today" {
		s += " " + w.Value
	}
	return s
}

type checkResult struct {
	Met    bool              `json:"met"`
	Status int               `json:"status"`
	Value  string            `json:"value"`
	Vars   map[string]string `json:"vars"`
	Why    string            `json:"why"`
	Output string            `json:"output"` // first 4 KB
	Fields []string          `json:"fields"` // JSON fields found, for the dashboard's field picker
}

// runCheck runs the check step and evaluates the condition. An error means the check itself couldn't run.
func runCheck(ctx context.Context, j *Job) (*checkResult, error) {
	w := j.When
	limit := 30 * time.Second
	if j.Timeout > 0 {
		limit = j.Timeout
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	var out []byte
	res := &checkResult{Vars: map[string]string{}}
	if kind, _ := (&Job{Target: w.Target}).kind(); kind == "http" {
		var body io.Reader
		if w.Body != "" {
			body = strings.NewReader(w.Body)
		}
		req, err := http.NewRequestWithContext(ctx, w.Method, w.Target, body)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "cronhop")
		for k, v := range w.Headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("check: %w", err)
		}
		defer resp.Body.Close()
		res.Status = resp.StatusCode
		if out, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20)); err != nil {
			return nil, fmt.Errorf("check: %w", err)
		}
	} else {
		var buf bytes.Buffer
		err := runCmd(ctx, &Job{Target: w.Target, Command: w.Command}, kind, &buf)
		var exit *exec.ExitError
		switch {
		case ctx.Err() == context.DeadlineExceeded:
			return nil, fmt.Errorf("check timed out after %s", limit)
		case errors.As(err, &exit):
			res.Status = exit.ExitCode() // a non-zero exit is a result, not an error: conditions can test it
		case err != nil:
			return nil, fmt.Errorf("check: %w", err)
		}
		out = buf.Bytes()
	}
	return res, w.evaluate(out, res)
}

// evaluate reads the condition's field and variables from a result (output and res.Status) and tests the condition.
func (w *When) evaluate(out []byte, res *checkResult) error {
	res.Output = string(out[:min(len(out), 4096)])

	var doc any
	isJSON := false
	if dec := json.NewDecoder(bytes.NewReader(out)); true {
		dec.UseNumber()
		isJSON = dec.Decode(&doc) == nil
	}
	if isJSON {
		res.Fields = jsonFields(doc, "", nil)
	}
	needJSON := (w.Path != "" && w.Path != "@status") || len(w.Vars) > 0
	if needJSON && !isJSON {
		if res.Status >= 400 {
			return fmt.Errorf("check: got HTTP %d (%s), not JSON", res.Status, http.StatusText(res.Status))
		}
		return errors.New("check: the output isn't JSON, so fields can't be read from it")
	}

	found := true
	switch w.Path {
	case "":
		res.Value = strings.TrimSpace(string(out))
	case "@status":
		res.Value = strconv.Itoa(res.Status)
	default:
		var v any
		v, found = jsonPath(doc, w.Path)
		res.Value = jsonString(v)
	}
	res.Vars["value"], res.Vars["status"] = res.Value, strconv.Itoa(res.Status)
	for name, p := range w.Vars {
		v, _ := jsonPath(doc, p)
		res.Vars[name] = jsonString(v)
	}
	res.Met, res.Why = w.compare(res.Value, found)
	return nil
}

func (w *When) compare(v string, found bool) (bool, string) {
	show := func(s string) string { return strconv.Quote(truncate(s, 60)) }
	switch w.Op {
	case "":
		return true, "no condition"
	case "exists":
		return found, w.Path + map[bool]string{true: " exists", false: " not found"}[found]
	case "not_exists":
		return !found, w.Path + map[bool]string{true: " exists", false: " not found"}[found]
	}
	if w.Op == "is_today" || w.Op == "not_today" {
		loc := w.loc
		if loc == nil {
			loc = time.Local
		}
		today := time.Now().In(loc).Format("2006-01-02")
		day := ""
		if found && v != "" {
			if len(v) == 10 { // a plain date (2026-11-28) is already a local calendar day
				day = v
			} else if t, err := parseTime(v); err == nil {
				day = t.In(loc).Format("2006-01-02")
			} else {
				return false, err.Error()
			}
		}
		is := day == today
		return is == (w.Op == "is_today"), fmt.Sprintf("%s, today is %s", orDefault(day, "no date"), today)
	}
	if w.Op == "older_than" || w.Op == "newer_than" {
		if !found || v == "" { // never happened: older than any age
			return w.Op == "older_than", w.Path + " is empty, so it counts as never"
		}
		t, err := parseTime(v)
		if err != nil {
			return false, err.Error()
		}
		age, _ := parseAge(w.Value)
		ago := time.Since(t).Round(time.Minute)
		return (ago > age) == (w.Op == "older_than"), fmt.Sprintf("%s was %s ago, %s %s", show(v), ago, whenOps[w.Op], w.Value)
	}
	if !found {
		return false, w.Path + " not found"
	}
	var ok bool
	switch w.Op {
	case "equals":
		ok = v == strings.TrimSpace(w.Value)
	case "not_equals":
		ok = v != strings.TrimSpace(w.Value)
	case "contains":
		ok = strings.Contains(v, w.Value)
	case "not_contains":
		ok = !strings.Contains(v, w.Value)
	case "matches":
		ok = w.re.MatchString(v)
	default:
		a, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return false, show(v) + " isn't a number"
		}
		b, _ := strconv.ParseFloat(strings.TrimSpace(w.Value), 64)
		ok = map[string]bool{"gt": a > b, "gte": a >= b, "lt": a < b, "lte": a <= b}[w.Op]
	}
	return ok, fmt.Sprintf("%s %s %s", show(v), whenOps[w.Op], show(w.Value))
}

// parseAge reads a duration like 24h, 90m or 2d.
func parseAge(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if n, ok := strings.CutSuffix(s, "d"); ok {
		if d, err := strconv.Atoi(n); err == nil && d > 0 {
			return time.Duration(d) * 24 * time.Hour, nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("age %q: use a duration like 30m, 24h or 2d", s)
	}
	return d, nil
}

// parseTime reads a timestamp: RFC 3339 (2026-11-28T15:19:24Z), a date, or Unix seconds or milliseconds.
func parseTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n > 1e12 { // milliseconds
			return time.UnixMilli(n), nil
		}
		return time.Unix(n, 0), nil
	}
	return time.Time{}, fmt.Errorf("%q isn't a date or time", truncate(s, 40))
}

// jsonPath reads a.b.0.c from a decoded JSON document.
func jsonPath(doc any, path string) (any, bool) {
	cur := doc
	for _, seg := range strings.Split(strings.TrimPrefix(strings.TrimPrefix(path, "$"), "."), ".") {
		switch c := cur.(type) {
		case map[string]any:
			v, ok := c[seg]
			if !ok {
				return nil, false
			}
			cur = v
		case []any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(c) {
				return nil, false
			}
			cur = c[i]
		default:
			return nil, false
		}
	}
	return cur, true
}

func jsonString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// jsonFields lists the paths in a JSON document (first array item only), for picking fields in the dashboard.
func jsonFields(v any, prefix string, out []string) []string {
	if len(out) >= 200 {
		return out
	}
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			out = append(out, p)
			out = jsonFields(val, p, out)
		}
	case []any:
		if len(x) > 0 {
			p := "0"
			if prefix != "" {
				p = prefix + ".0"
			}
			out = append(out, p)
			out = jsonFields(x[0], p, out)
		}
	}
	return out
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func render(s string, vars map[string]string, esc func(string) string) string {
	return varRe.ReplaceAllStringFunc(s, func(m string) string {
		v, ok := vars[varRe.FindStringSubmatch(m)[1]]
		if !ok {
			return m
		}
		return esc(v)
	})
}

// withVars fills {{name}} in the job with values from the check. Values are untrusted remote data, so they're
// shell-quoted in commands, URL-escaped in URLs and stripped of line breaks in headers.
func (j *Job) withVars(vars map[string]string) *Job {
	c := *j
	c.Command = render(j.Command, vars, shellQuote)
	if kind, _ := j.kind(); kind == "http" {
		c.Target = render(j.Target, vars, url.QueryEscape)
		c.Body = render(j.Body, vars, func(s string) string { return s })
		c.Headers = map[string]string{}
		for k, v := range j.Headers {
			c.Headers[k] = render(v, vars, func(s string) string { return strings.NewReplacer("\r", "", "\n", "").Replace(s) })
		}
	}
	return &c
}
