package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
)

// Secrets are written in jobs as {{secret.NAME}} and filled in only when a job runs, so the config file, the
// dashboard and exports never hold the value. On macOS values live in the login Keychain; elsewhere in a
// private file in the state directory. CRONHOP_SECRET_<NAME> in the environment overrides both (containers, CI).

var (
	secretRe     = regexp.MustCompile(`\{\{\s*secret\.([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`)
	secretNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	secretMu     sync.Mutex
)

const keychainService = "cronhop"

func useKeychain() bool { return runtime.GOOS == "darwin" && os.Getenv("CRONHOP_SECRETS") != "file" }

// The names file lists the secrets (on macOS the values are in the Keychain; on other systems here too).
func secretsPath() string { return filepath.Join(stateDir(), "secrets.json") }

func readSecretFile() map[string]string {
	m := map[string]string{}
	if b, err := os.ReadFile(secretsPath()); err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

func writeSecretFile(m map[string]string) error {
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	tmp := secretsPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, secretsPath())
}

func secretNames() []string {
	secretMu.Lock()
	defer secretMu.Unlock()
	var names []string
	for n := range readSecretFile() {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func getSecret(name string) (string, error) {
	if v, ok := os.LookupEnv("CRONHOP_SECRET_" + name); ok {
		return v, nil
	}
	secretMu.Lock()
	defer secretMu.Unlock()
	m := readSecretFile()
	v, ok := m[name]
	if !ok {
		return "", fmt.Errorf("secret %s isn't set (Settings → Secrets, or `cronhop secret set %s`)", name, name)
	}
	if !useKeychain() {
		return v, nil
	}
	// shortcut: `security -w` prints non-ASCII passwords as hex; fine for tokens and keys.
	out, err := exec.Command("security", "find-generic-password", "-s", keychainService, "-a", name, "-w").Output()
	if err != nil {
		return "", fmt.Errorf("secret %s: not in the Keychain: %v", name, err)
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

func setSecret(name, value string) error {
	if !secretNameRe.MatchString(name) {
		return errors.New("secret names use letters, digits and _, and don't start with a digit")
	}
	if value == "" {
		return errors.New("the secret's value is empty")
	}
	secretMu.Lock()
	defer secretMu.Unlock()
	m := readSecretFile()
	if useKeychain() {
		// Sent on stdin (security -i) as hex, so the value never shows up in a process list or needs quoting.
		cmd := exec.Command("security", "-i")
		cmd.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -U -s %s -a %s -l %s -X %s\n",
			keychainService, name, "cronhop."+name, hex.EncodeToString([]byte(value))))
		if out, err := cmd.CombinedOutput(); err != nil || bytes.Contains(out, []byte("rror")) {
			return fmt.Errorf("save to the Keychain: %v %s", err, strings.TrimSpace(string(out)))
		}
		value = "" // the file only lists the name
	}
	m[name] = value
	return writeSecretFile(m)
}

func deleteSecret(name string) error {
	secretMu.Lock()
	defer secretMu.Unlock()
	m := readSecretFile()
	if _, ok := m[name]; !ok {
		return fmt.Errorf("no secret named %s", name)
	}
	if useKeychain() {
		exec.Command("security", "delete-generic-password", "-s", keychainService, "-a", name).Run()
	}
	delete(m, name)
	return writeSecretFile(m)
}

// fillSecrets replaces {{secret.NAME}} in s; it returns the values used, for redacting output.
func fillSecrets(s string, used map[string]string) (string, error) {
	var err error
	out := secretRe.ReplaceAllStringFunc(s, func(m string) string {
		name := secretRe.FindStringSubmatch(m)[1]
		v, ok := used[name]
		if !ok {
			var e error
			if v, e = getSecret(name); e != nil {
				err = e
				return m
			}
			used[name] = v
		}
		return v
	})
	return out, err
}

// withSecrets returns a copy of the job (and its check) with secrets filled in, plus the values used.
func (j *Job) withSecrets() (*Job, map[string]string, error) {
	used := map[string]string{}
	var errs []error
	fill := func(s string) string {
		out, err := fillSecrets(s, used)
		if err != nil {
			errs = append(errs, err)
		}
		return out
	}
	fillMap := func(m map[string]string) map[string]string {
		if m == nil {
			return nil
		}
		c := map[string]string{}
		for k, v := range m {
			c[k] = fill(v)
		}
		return c
	}
	c := *j
	c.Command, c.Target, c.Body, c.Headers = fill(j.Command), fill(j.Target), fill(j.Body), fillMap(j.Headers)
	if j.When != nil {
		w := *j.When
		w.Command, w.Target, w.Body, w.Headers = fill(w.Command), fill(w.Target), fill(w.Body), fillMap(w.Headers)
		c.When = &w
	}
	return &c, used, errors.Join(errs...)
}

// usesSecrets lists the secret names a job refers to.
func (j *Job) usesSecrets() []string {
	var all []string
	add := func(s string) {
		for _, m := range secretRe.FindAllStringSubmatch(s, -1) {
			all = append(all, m[1])
		}
	}
	add(j.Command + j.Target + j.Body)
	for _, v := range j.Headers {
		add(v)
	}
	if w := j.When; w != nil {
		add(w.Command + w.Target + w.Body)
		for _, v := range w.Headers {
			add(v)
		}
	}
	return all
}

// redactWriter hides secret values in job output before it reaches the log.
// shortcut: replaces within each Write; a value split across two writes slips through. Fine for line-based output.
type redactWriter struct {
	w io.Writer
	r *strings.Replacer
}

func redacting(w io.Writer, used map[string]string) io.Writer {
	var pairs []string
	for _, v := range used {
		if len(v) >= 4 { // hiding "a" or "1" would mangle the whole log
			pairs = append(pairs, v, "[secret]")
		}
	}
	if len(pairs) == 0 {
		return w
	}
	return redactWriter{w, strings.NewReplacer(pairs...)}
}

func (r redactWriter) Write(p []byte) (int, error) {
	if _, err := io.WriteString(r.w, r.r.Replace(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}

// sensitiveHeader reports whether a header usually carries a credential.
func sensitiveHeader(name string) bool {
	n := strings.ToLower(name)
	for _, s := range []string{"authorization", "cookie", "token", "secret", "api-key", "apikey", "x-key", "password"} {
		if strings.Contains(n, s) {
			return true
		}
	}
	return false
}

// liftSecrets moves credentials typed straight into jobs' headers into secrets, leaving {{secret.NAME}} behind.
// "Bearer abc" becomes "Bearer {{secret.HOST_TOKEN}}". With store false nothing is saved (for exports).
// It returns the names it made.
func liftSecrets(jobs []*Job, store bool) ([]string, error) {
	byValue := map[string]string{}
	taken := map[string]bool{}
	for _, n := range secretNames() {
		taken[n] = true
		if store {
			if v, err := getSecret(n); err == nil {
				byValue[v] = n // the same token again reuses its secret
			}
		}
	}
	var made []string
	lift := func(target string, headers map[string]string) error {
		for k, v := range headers {
			if !sensitiveHeader(k) || secretRe.MatchString(v) || varRe.MatchString(v) || strings.TrimSpace(v) == "" {
				continue
			}
			prefix, val := "", v
			if i := strings.IndexByte(v, ' '); i > 0 && i < 10 && !strings.Contains(v[i+1:], " ") { // a scheme: Bearer, Basic, Token
				prefix, val = v[:i+1], v[i+1:]
			}
			name, ok := byValue[val]
			if !ok {
				name = secretNameFor(target, k, taken)
				taken[name] = true
				if store {
					if err := setSecret(name, val); err != nil {
						return err
					}
				}
				byValue[val] = name
				made = append(made, name)
			}
			headers[k] = prefix + "{{secret." + name + "}}"
		}
		return nil
	}
	for _, j := range jobs {
		if err := lift(j.Target, j.Headers); err != nil {
			return made, err
		}
		if j.When != nil {
			if err := lift(j.When.Target, j.When.Headers); err != nil {
				return made, err
			}
		}
	}
	return made, nil
}

var nonAlnum = regexp.MustCompile(`[^A-Z0-9]+`)

// secretNameFor names a secret after the site it's for: api.example.com + Authorization -> EXAMPLE_COM_TOKEN.
func secretNameFor(target, header string, taken map[string]bool) string {
	host := "JOB"
	if u, err := url.Parse(target); err == nil && u.Hostname() != "" {
		host = strings.TrimPrefix(strings.TrimPrefix(u.Hostname(), "www."), "api.")
	}
	kind := "TOKEN"
	if h := strings.ToLower(header); h != "authorization" && h != "proxy-authorization" {
		kind = header
	}
	base := strings.Trim(nonAlnum.ReplaceAllString(strings.ToUpper(host+"_"+kind), "_"), "_")
	if base == "" || base[0] >= '0' && base[0] <= '9' {
		base = "S_" + base
	}
	name := base
	for i := 2; taken[name]; i++ {
		name = fmt.Sprintf("%s_%d", base, i)
	}
	return name
}
