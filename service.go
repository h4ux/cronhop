package main

import (
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

const launchdLabel = "io.github.h4ux.cronhop"

// serviceEnv is passed to the service so jobs see the same PATH (and custom config path) as the installing shell.
func serviceEnv() map[string]string {
	env := map[string]string{"PATH": os.Getenv("PATH"), "HOME": homeDir()}
	for _, k := range []string{"CRONHOP_CONFIG", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		if v := os.Getenv(k); v != "" {
			env[k] = v
		}
	}
	return env
}

func installService(path, webAddr string) error {
	if err := ensureConfig(path); err != nil {
		return err
	}
	if _, err := loadConfig(path); err != nil {
		return fmt.Errorf("fix the config first: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	switch runtime.GOOS {
	case "darwin":
		args := []string{exe, "tray"} // the menu bar app also schedules
		if webAddr != "" {
			args = append(args, "--web", webAddr)
		}
		return installLaunchd(args)
	case "linux":
		args := []string{exe, "daemon"}
		if webAddr != "" {
			args = append(args, "--web", webAddr)
		}
		return installSystemd(args)
	}
	return fmt.Errorf("install isn't supported on %s; run `cronhop daemon` from your init system", runtime.GOOS)
}

func uninstallService() error {
	switch runtime.GOOS {
	case "darwin":
		p := launchdPath()
		exec.Command("launchctl", "bootout", fmt.Sprintf("gui/%d/%s", os.Getuid(), launchdLabel)).Run()
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	case "linux":
		system := os.Geteuid() == 0
		p := systemdPath(system)
		systemctl(system, "disable", "--now", "cronhop").Run()
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		systemctl(system, "daemon-reload").Run()
	default:
		return fmt.Errorf("not supported on %s", runtime.GOOS)
	}
	fmt.Println("cronhop service removed. Your config, history and logs are kept.")
	return nil
}

// --- macOS: launchd agent, runs the tray in your login session ---

func launchdPath() string {
	return filepath.Join(homeDir(), "Library", "LaunchAgents", launchdLabel+".plist")
}

func launchdPlist(args []string, env map[string]string, logPath string) string {
	esc := func(s string) string {
		var b strings.Builder
		xml.EscapeText(&b, []byte(s))
		return b.String()
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>` + launchdLabel + `</string>
  <key>ProgramArguments</key>
  <array>
`)
	for _, a := range args {
		b.WriteString("    <string>" + esc(a) + "</string>\n")
	}
	b.WriteString("  </array>\n  <key>EnvironmentVariables</key>\n  <dict>\n")
	for _, k := range sortedKeys(env) {
		b.WriteString("    <key>" + esc(k) + "</key><string>" + esc(env[k]) + "</string>\n")
	}
	b.WriteString(`  </dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
  <key>ProcessType</key><string>Interactive</string>
  <key>StandardOutPath</key><string>` + esc(logPath) + `</string>
  <key>StandardErrorPath</key><string>` + esc(logPath) + `</string>
</dict>
</plist>
`)
	return b.String()
}

func writeLaunchd(args []string) (logPath string, err error) {
	p := launchdPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return "", err
	}
	logPath = filepath.Join(stateDir(), "cronhop.log")
	return logPath, os.WriteFile(p, []byte(launchdPlist(args, serviceEnv(), logPath)), 0o644)
}

// brewService reports whether `brew services` starts cronhop at login (then cronhop's own login item stays off).
func brewService() bool {
	_, err := os.Stat(filepath.Join(homeDir(), "Library", "LaunchAgents", "homebrew.mxcl.cronhop.plist"))
	_, err2 := os.Stat(filepath.Join(homeDir(), "Library", "LaunchAgents", "sh.brew.cronhop.plist"))
	return err == nil || err2 == nil
}

func loginItemOn() bool { _, err := os.Stat(launchdPath()); return err == nil }

// setLoginItem turns starting at login on or off from the menu bar. It only writes or removes the agent: the
// running app is already the one in the menu bar, and booting it out would quit it.
func setLoginItem(on bool) error {
	if !on {
		return os.Remove(launchdPath())
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	_, err = writeLaunchd([]string{exe, "tray"})
	return err
}

func installLaunchd(args []string) error {
	logPath, err := writeLaunchd(args)
	if err != nil {
		return err
	}
	p := launchdPath()
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	exec.Command("launchctl", "bootout", domain+"/"+launchdLabel).Run() // replace a previous install
	if out, err := exec.Command("launchctl", "bootstrap", domain, p).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl bootstrap: %v: %s", err, out)
	}
	fmt.Printf("cronhop installed: it starts at login and is running in your menu bar now.\nService log: %s\n", logPath)
	return nil
}

// --- Linux: systemd. A user service normally; a system service when run as root. ---

func systemdPath(system bool) string {
	if system {
		return "/etc/systemd/system/cronhop.service"
	}
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "systemd", "user", "cronhop.service")
	}
	return filepath.Join(homeDir(), ".config", "systemd", "user", "cronhop.service")
}

// sdQuote quotes one ExecStart/Environment word for systemd.
func sdQuote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$")
	return `"` + r.Replace(s) + `"`
}

func systemdUnit(args []string, env map[string]string, system bool) string {
	var exe []string
	for _, a := range args {
		exe = append(exe, sdQuote(a))
	}
	var b strings.Builder
	b.WriteString(`[Unit]
Description=cronhop: cron jobs for local, SSH and HTTP targets
Documentation=https://github.com/h4ux/cronhop
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=` + strings.Join(exe, " ") + `
Restart=on-failure
RestartSec=10
`)
	for _, k := range sortedKeys(env) {
		b.WriteString("Environment=" + sdQuote(k+"="+env[k]) + "\n")
	}
	target := "default.target"
	if system {
		target = "multi-user.target"
	}
	b.WriteString("\n[Install]\nWantedBy=" + target + "\n")
	return b.String()
}

func systemctl(system bool, args ...string) *exec.Cmd {
	if !system {
		args = append([]string{"--user"}, args...)
	}
	return exec.Command("systemctl", args...)
}

func installSystemd(args []string) error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New("systemd not found; run `cronhop daemon` from your init system instead")
	}
	system := os.Geteuid() == 0
	p := systemdPath(system)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte(systemdUnit(args, serviceEnv(), system)), 0o644); err != nil {
		return err
	}
	for _, a := range [][]string{{"daemon-reload"}, {"enable", "cronhop"}, {"restart", "cronhop"}} {
		if out, err := systemctl(system, a...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %s: %v: %s", strings.Join(a, " "), err, strings.TrimSpace(string(out)))
		}
	}
	flag := " --user"
	if system {
		flag = ""
	} else if u, err := user.Current(); err == nil {
		// Without lingering, a user service stops when you log out of the server.
		if out, err := exec.Command("loginctl", "enable-linger", u.Username).CombinedOutput(); err != nil {
			fmt.Printf("warning: couldn't enable lingering (%s), so cronhop stops when you log out.\n"+
				"Fix it with: sudo loginctl enable-linger %s\n", strings.TrimSpace(string(out)), u.Username)
		}
	}
	fmt.Printf("cronhop installed and running as a systemd%s service.\n  status: systemctl%s status cronhop\n  logs:   journalctl%s -u cronhop -f\n",
		map[bool]string{true: "", false: " user"}[system], flag, flag)
	return nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
